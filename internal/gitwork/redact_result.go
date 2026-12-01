package gitwork

import "issue-desk-worker/internal/process"

// Redact before any error formatting can truncate a credential.
func (c Config) redactResult(out process.Result) process.Result {
	if c.RedactStderr != nil {
		out.Err = c.RedactStderr(out.Err)
	}
	return out
}
