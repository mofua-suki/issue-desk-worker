package journal

// WorkspaceRecovery identifies both trees and the provenance of a recovered job.
type WorkspaceRecovery struct {
	OldTree    string `json:"oldTree"`
	Tree       string `json:"tree"`
	Head       string `json:"head"`
	Branch     string `json:"branch"`
	Generation int    `json:"generation"`
	Epoch      int64  `json:"epoch"`
}
