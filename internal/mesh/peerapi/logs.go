package peerapi

import (
	"encoding/json"
	"net/url"
	"time"
)

// PathLogs: POST, leader to a node. A LogsRequest in (LogsRequestMax at most), a LogsResult out
// (8 MiB at most, which the caller enforces with mesh.WithResponseLimit). The node answers from its own log
// store, whether or not the project is homed there. A node of a release without logs answers 404.
const PathLogs = "/peer/v1/projects/{ref}/logs"

// LogsPath is PathLogs for a project.
func LogsPath(ref string) string { return "/peer/v1/projects/" + url.PathEscape(ref) + "/logs" }

// LogsRequestMax is the cap of a LogsRequest's body, for mesh.DecodeBodyMax. The longest query is
// 128 KiB and JSON writes some of its characters (<, >, &, controls) as 6 bytes each.
const LogsRequestMax = 1 << 20

// LogsVersion is the V of a LogsRequest. A node that gets another version does not answer.
const LogsVersion = 1

// LogsRequest asks a node for its part of a log query.
type LogsRequest struct {
	V   int    `json:"v"`
	SQL string `json:"sql"`
	// From and To are the bounds of the query (the zero time leaves an end open); Now is the
	// leader's clock, which now() in the SQL reads on every node.
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	Now  time.Time `json:"now"`
	// Withhold hides statement text, as for the leader's own records.
	Withhold bool `json:"withhold,omitempty"`
}

// LogsResult is a node's part of a log query.
type LogsResult struct {
	// Partial is a logql.Partial: the result before HAVING, the final ORDER BY and LIMIT.
	Partial json.RawMessage `json:"partial,omitempty"`
	// Present are the streams that have records in the range, for a query that lists them.
	Present []string `json:"present,omitempty"`
	// Truncated reports that a scan bound was hit; every record at or after Horizon was read.
	Truncated bool      `json:"truncated,omitempty"`
	Horizon   time.Time `json:"horizon"`
	// Unavailable says why the node does not collect a stream (stream name to reason). The node
	// also uses it to say that logs are disabled on it or that it is busy.
	Unavailable map[string]string `json:"unavailable,omitempty"`
}
