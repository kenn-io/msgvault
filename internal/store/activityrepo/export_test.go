package activityrepo

// SetContactLockChunkForTest overrides the per-query person lock chunk size.
func (r *Repository) SetContactLockChunkForTest(size int) { r.contactLockChunk = size }
