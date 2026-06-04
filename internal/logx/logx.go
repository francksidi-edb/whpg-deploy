package logx

// Logger is the minimal interface step packages use to emit progress.
// Both the CLI (writes to stderr) and the HTTP server (fans out over SSE) implement it.
type Logger interface {
	Info(msg string)
	Warn(msg string)
	Error(msg string)
}

// Discard is a logger that throws away all output. Useful for tests.
type Discard struct{}

func (Discard) Info(string)  {}
func (Discard) Warn(string)  {}
func (Discard) Error(string) {}
