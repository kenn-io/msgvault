package cmd

type restartError struct {
	port int
}

func (r *restartError) Error() string { return "daemon restart requested" }
