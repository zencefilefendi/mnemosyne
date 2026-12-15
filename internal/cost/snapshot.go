package cost

// Selection scopes a report without changing the research agent's workflow.
// An empty SessionIDs list selects every execution with evidence in the project.
type Selection struct {
	SessionIDs      []string
	ThroughSequence int64
}

// Snapshot records the exact execution scope and global inclusive evidence bound
// read in one database transaction. It contains no mutable accounting state.
type Snapshot struct {
	SessionIDs      []string `json:"session_ids"`
	ThroughSequence int64    `json:"through_sequence"`
	Records         []Record `json:"records"`
}
