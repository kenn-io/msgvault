package daemonjobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/mediasearch"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/mediasubmit"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/attachmentjournal"
	"go.kenn.io/msgvault/internal/store/docbank"
)

const (
	MediaSubmitJob        = "beeper-media-submit"
	beeperMediaSubmitCron = "* * * * *"
	beeperMediaGateLabel  = "Stored media submission"
)

// beeperMediaGateWait bounds each wait for the operation gate; a busy gate ends
// the pass. Variable only so tests can shorten it.
var beeperMediaGateWait = 30 * time.Second

// beeperMediaGate takes the operation gate for one media Store step.
func beeperMediaGate(gate api.LabeledOperationGate, label string) func(context.Context) (func(), bool) {
	if gate == nil {
		return nil
	}
	return func(ctx context.Context) (func(), bool) {
		waitCtx, cancel := context.WithTimeout(ctx, beeperMediaGateWait)
		defer cancel()
		return gate.BeginLabeledWorkContext(waitCtx, label)
	}
}

// withBeeperMediaGate runs a setup Store write under the operation gate.
func withBeeperMediaGate(ctx context.Context, gate api.LabeledOperationGate, label string, write func() error) error {
	if gate == nil {
		return write()
	}
	release, ok := beeperMediaGate(gate, label)(ctx)
	if !ok {
		return errors.New("operation gate unavailable for " + label)
	}
	defer release()
	return write()
}

func ConfigureStoredMedia(
	ctx context.Context,
	sched *scheduler.Scheduler,
	gate api.LabeledOperationGate,
	st *store.Store,
	blobs *attachmentstore.Store,
	spoolDir string,
	attachmentsDir string,
	cfg config.DocbankIntegrationConfig,
	logger *slog.Logger,
) error {
	settingErr := withBeeperMediaGate(ctx, gate, beeperMediaGateLabel, func() error {
		return st.SetVoiceTranscriptSearch(ctx, cfg.Enabled && cfg.VoiceTranscriptSearch)
	})
	// The mirror reports its own setup failure independently of the audio route.
	_ = configureDocbankAttachmentJob(ctx, sched, gate, st, blobs, attachmentsDir, cfg, logger)
	if !cfg.Enabled || settingErr != nil {
		return errors.Join(settingErr, removeBeeperMediaRoute(ctx, sched, gate, st))
	}
	err := addBeeperMediaRoute(ctx, sched, gate, st, blobs, spoolDir, cfg, logger)
	if err != nil {
		err = errors.Join(err, removeBeeperMediaRoute(ctx, sched, gate, st))
	}
	return err
}

// configureDocbankAttachmentJob registers the attachment mirror independently of the audio route.
func configureDocbankAttachmentJob(
	ctx context.Context,
	sched *scheduler.Scheduler,
	gate api.LabeledOperationGate,
	st *store.Store,
	blobs *attachmentstore.Store,
	attachmentsDir string,
	cfg config.DocbankIntegrationConfig,
	logger *slog.Logger,
) error {
	err := func() error {
		destination := ""
		if cfg.Enabled && cfg.AttachmentUploadConsent {
			var err error
			destination, err = AttachmentDestination(ctx, st, cfg)
			if err != nil {
				return err
			}
		}
		sched.RemoveJob(api.DocbankAttachmentMirrorJob)
		if err := withBeeperMediaGate(ctx, gate, docbankAttachmentGateLabel, func() error {
			return docbank.New(st).RemoveInactiveDocbankAttachmentConsumers(ctx, destination)
		}); err != nil {
			return err
		}
		if destination == "" {
			return nil
		}
		client, err := docbankmedia.NewClient(strings.TrimRight(strings.TrimSpace(cfg.URL), "/"), cfg.ResolveAPIKey, docbankmedia.WithTrustPrivateNetwork(cfg.TrustPrivateNetwork))
		if err != nil {
			return err
		}
		options := mediasubmit.AttachmentMirrorOptions{URL: cfg.URL, Folder: cfg.MirrorFolder(), AttachmentsDir: attachmentsDir, DocumentProfile: cfg.DocumentProfile}
		mirror := mediasubmit.NewAttachmentMirror(st, blobs, client, destination, options).
			WithOperationGate(beeperMediaGate(gate, docbankAttachmentGateLabel))
		return sched.AddJob(scheduler.Job{
			Name: api.DocbankAttachmentMirrorJob, Schedule: beeperMediaSubmitCron,
			Run: func(ctx context.Context) error {
				more, err := mirror.RunBatch(ctx)
				if err != nil && logger != nil && !errors.Is(err, context.Canceled) {
					logger.Warn("Docbank attachment mirror failed", "error", err)
				}
				return docbankAttachmentJobError(more, err)
			},
		})
	}()
	if err != nil && logger != nil {
		logger.Warn("Docbank attachment mirror unavailable", "error", err)
	}
	return err
}

// docbankAttachmentJobError asks for a follow-up pass while keeping failures visible.
func docbankAttachmentJobError(more bool, err error) error {
	switch {
	case !more:
		return err
	case err == nil:
		return scheduler.ErrReschedule
	default:
		return &scheduler.RescheduleError{Err: err}
	}
}

// removeBeeperMediaRoute drops the job and its journal consumer; receipts stay.
func removeBeeperMediaRoute(ctx context.Context, sched *scheduler.Scheduler, gate api.LabeledOperationGate, st *store.Store) error {
	sched.RemoveJob(MediaSubmitJob)
	err := withBeeperMediaGate(ctx, gate, beeperMediaGateLabel, func() error {
		return st.UnregisterAttachmentChangeConsumer(ctx, docbank.BeeperMediaAttachmentConsumerKey)
	})
	if errors.Is(err, attachmentjournal.ErrConsumerMissing) {
		return nil
	}
	return err
}

func addBeeperMediaRoute(
	ctx context.Context,
	sched *scheduler.Scheduler,
	gate api.LabeledOperationGate,
	st *store.Store,
	blobs *attachmentstore.Store,
	spoolDir string,
	cfg config.DocbankIntegrationConfig,
	logger *slog.Logger,
) error {
	client, destination, err := docbankMediaClient(ctx, st, cfg)
	if err != nil {
		return err
	}
	// Without upload consent the job only records local discovery.
	var submitClient *docbankmedia.Client
	if cfg.AllSourcesUploadConsent {
		submitClient = client
		if err := withBeeperMediaGate(ctx, gate, beeperMediaGateLabel, func() error {
			return docbank.New(st).ReconsiderBlockedBeeperMediaOperations(ctx, destination)
		}); err != nil {
			return err
		}
	}
	submitter := mediasubmit.NewMediaSubmitter(st, blobs, submitClient, destination, spoolDir).
		WithASRProfile(cfg.ASRProfile).WithOperationGate(beeperMediaGate(gate, beeperMediaGateLabel))
	if cfg.VoiceTranscriptSearch {
		submitter.WithVoiceTranscriptSearch(client)
	}
	return sched.AddJob(scheduler.Job{
		Name:     MediaSubmitJob,
		Schedule: beeperMediaSubmitCron,
		Run: func(ctx context.Context) error {
			result, err := submitter.RunBatch(ctx)
			if err != nil {
				return err
			}
			if logger != nil && (result.Examined > 0 || result.Journaled > 0) {
				logger.Debug("Stored media submission pass", "examined", result.Examined,
					"journaled", result.Journaled, "pending", result.Pending,
					"retained", result.Retained, "blocked", result.Blocked)
			}
			return nil
		},
	})
}

// docbankMediaClient builds the Docbank client and the destination key that
// the media job and the Web reader share.
func docbankMediaClient(
	ctx context.Context, st *store.Store, cfg config.DocbankIntegrationConfig,
) (*docbankmedia.Client, string, error) {
	client, err := docbankmedia.NewClient(cfg.URL, cfg.ResolveAPIKey, docbankmedia.WithTrustPrivateNetwork(cfg.TrustPrivateNetwork))
	if err != nil {
		return nil, "", err
	}
	archiveUID, err := st.ArchiveUIDContext(ctx)
	if err != nil {
		return nil, "", err
	}
	return client, docbankmedia.DestinationKey(cfg.URL, archiveUID), nil
}

// NewMessageRecordingReader lists archived audio even when Docbank is off.
func NewMessageRecordingReader(
	ctx context.Context, st *store.Store, cfg config.DocbankIntegrationConfig,
) (*mediasearch.MessageRecordingReader, error) {
	reader := &mediasearch.MessageRecordingReader{Store: st}
	if !cfg.Enabled {
		return reader, nil
	}
	client, destination, err := docbankMediaClient(ctx, st, cfg)
	if err != nil {
		return reader, err
	}
	reader.Client, reader.Destination, reader.UploadConsent = client, destination, cfg.AllSourcesUploadConsent
	reader.SearchProfile = strings.TrimSpace(cfg.RecordingSearchProfile)
	return reader, nil
}

const docbankAttachmentGateLabel = "docbank attachment mirror"

func docbankAttachmentDestinationKey(endpoint, archiveUID, folder string) string {
	digest := sha256.Sum256([]byte("docbank-attachments/v1\x00" + strings.TrimRight(strings.TrimSpace(endpoint), "/") + "\x00" + archiveUID + "\x00" + folder))
	return "attachments:" + hex.EncodeToString(digest[:])
}

func NewDocbankAttachmentReader(ctx context.Context, st *store.Store, cfg config.DocbankIntegrationConfig, client *docbankmedia.Client) (*mediasearch.DocbankAttachmentReader, error) {
	if !cfg.Enabled || !cfg.AttachmentUploadConsent {
		return nil, nil //nolint:nilnil // a nil reader means attachment mirroring is off; callers branch on it
	}
	destination, err := AttachmentDestination(ctx, st, cfg)
	if err != nil {
		return nil, err
	}
	return &mediasearch.DocbankAttachmentReader{Store: docbank.New(st), Client: client, Destination: destination, Folder: cfg.MirrorFolder(), SearchProfile: cfg.AttachmentSearchProfile}, nil
}

func AttachmentDestination(ctx context.Context, st *store.Store, cfg config.DocbankIntegrationConfig) (string, error) {
	uid, err := st.ArchiveUIDContext(ctx)
	if err != nil {
		return "", err
	}
	return docbankAttachmentDestinationKey(cfg.URL, uid, cfg.MirrorFolder()), nil
}
