package cmd

type restartRequest struct {
	port int
}

func (r *restartRequest) Error() string { return "daemon restart requested" }
