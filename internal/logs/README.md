# internal/logs

The records behind Studio's log pages and the MCP log tools. The daemon records what its proxy serves, a separate process reads the services' journal, and the Management API answers Studio's SQL over what both wrote. No SQL runs in a database, and there is no Logflare and no new Go module.

```
supavise serve                                   supavise logs-collect (supavise-logs.service)
  proxy --RequestRecorder--> edge                  journalctl -f --> collect
                              |                                      |
                     store: logstore/gateway                 store: logstore/journal
                              |                                      |
  API --Querier--> query --> logql  <------------ reads both --------+
                     |  daemon writes logstore/control; collector writes journal/status.json
                     +--mesh peer call--> the same engine on each other node
```

## Packages

| Package | Job |
|---|---|
| `internal/logs` | `Stream`, `Record`, `Scan`/`Source`/`Sink`, `Querier`, `Request`/`RequestRecorder`, `Cut`, `Hydrate`, and the `Control` and `Status` files |
| `logtest` | An in-memory `Source` and `Sink` for tests |
| `logql` | Parser, checker, evaluator and partial merge of the ClickHouse subset |
| `store` | One writer per class (gateway, journal), one reader over both, caps, retention, sweep |
| `redact` | Redaction by shape at write, exact values at read |
| `edge` | `logs.Request` to `edge_logs`, `function_edge_logs` and `realtime_logs` rows |
| `collect` | The journal follower and the parser of each service |
| `query` | The engine: scan, other nodes, availability, fairness, function statistics |

The daemon side is wired in `internal/app/wire_logs.go`, the API in `internal/api/analytics.go`, the proxy hook in `internal/proxy/record.go`, the user, directories and unit in `internal/hostsetup/logs.go` and `deploy/systemd/supavise-logs.service`, the peer message in `internal/mesh/peerapi/logs.go` and the process in `cmd/supavise/cmd_logs_collect.go`. `[logs]` is `internal/config/logs.go`.

## Streams

`edge_logs`, `function_edge_logs` and `realtime_logs` are written by the daemon. `postgres_logs`, `auth_logs`, `postgrest_logs`, `storage_logs` and `supavisor_logs` are written by the collector (`FromJournal`). Studio asks for other sources (`function_logs`, `auth_audit_logs` and more); a query that names only those answers that Supavise does not collect them. Every record has a severity from the constants in `logs.go`, uppercase, because Studio compares them case-sensitively.

## Layout and the two processes

`<state_dir>/logstore/{gateway,journal}/<ref>/<stream>/<YYYYMMDDHH>-<n>.jsonl`, one JSON object per line, files 0640 and directories 0750. The hour is the record's, in UTC. The classes are separate so that a flood of requests cannot push out what the services logged. Each writer prunes and sweeps its own class only.

The two processes share two files, each written with a temporary file and a rename:

- `control/control.json` (daemon, every 5 seconds): whether logs are on, the node id, the registered refs, the replica identifiers, the journal class's limits, and whether and since when the running pooler writes JSON. A failed registry read writes nothing, so `generated` says how old the list is.
- `journal/status.json` (collector, every 5 seconds): whether it follows the journal, why not, and the counts of dropped and rejected lines. `query.CollectorAvailability` reads both.

The collector reads no config file, registry or project secret, and nothing in `control.json` reaches the `journalctl` arguments. It follows nothing until the daemon has written the file since the collector started (the first read of a file is not enough): after a rollback and a later upgrade, the file of the earlier daemon says that the pooler writes JSON since a time before the text period, which a client can write as it likes. A file older than 60 seconds deletes nothing.

It follows from its saved cursor. What lies more than ten minutes behind the follow (at the first start the whole retention, 28 days by default, so that lines from before logs were turned on are stored too) is the backlog: `journal/backlog.json` holds its place and its end, and a second pass, a `Collector` of its own with the same writer, reads it with a `journalctl` that does not follow, so that new lines do not wait for old ones. Both passes give an entry the same id. Neither moves its cursor past a record the writer lost for want of disk space: it waits, and reads from the saved place when the writer has room.

## Rules to keep

- **Attribution.** A project's own units are attributed by `_SYSTEMD_UNIT`. Storage and the pooler are attributed by one decoded field of a JSON line that must name a registered project. A ref in a message, URL or header does not count.
- **Pooler.** No pooler line is parsed unless the running pooler writes JSON and the line is newer than its start: a text pooler prints client-chosen names, and a newline in one can make a line that reads as another project's.
- **Redaction order.** Assemble the entry, decode structured text, redact values, serialize again without HTML escaping, then cap with `logs.Cut`. `Cut` also removes the token characters before a cut, so that part of a key does not survive it.
- **Read-side view** (`query/view.go`). Statement withholding and exact secret replacement run before the evaluator, so a search or a count cannot probe a hidden value. A query fails when the secrets cannot be loaded. Only values of 16 characters or more are replaced.
- **Errors.** Studio discards the rows of an answer with an `error`, so the engine sets one only when rows would mislead.
- **Nothing here fails a request or a lifecycle operation.** `RecordRequest` does not block, sinks drop what they cannot keep, and the daemon's loops recover their panics.

## Bounds

| Bound | Value |
|---|---|
| Query text | 128 KiB, 32k tokens, nesting 64, 16 `UNION ALL` arms, compiled regular expression 1000 instructions |
| Result | row queries 100 by default, 1000 at most (plus the tie rows of one millisecond); grouped queries have no row limit, at most 20,000 groups and 100,000 distinct values, and fail rather than cut; 32 MiB state, 8 MiB result |
| One query on one node | 1,000,000 records, 512 MiB of lines in the time range, 20 s (peers 15 s). A bound reached in an hour that holds more is placed to 100 ms: the scan reads the hour's times first, then the newest part that fits, and a row list keeps the rows from there on (`Notice`); a count or chart errors |
| Running queries | `NumCPU - 1`, from 1 to 4; 2 per project and per caller; 16 waiting, 10 s at most |
| Proxy records | per project 200/s, burst 1000; queue 8192 requests or 16 MiB, a quarter for one project |
| Journal records | per project and stream 200/s on the records' own time, burst 5000 |
| Stored fields | 16 KiB each, segments of 8 MiB; the caps count whole 4 KiB blocks per file; 512 files open |
| Disk | below the larger of 1 GiB and 5% free the oldest segments of the class are deleted to make room (5 s apart) and the class takes records only while it holds under 64 MiB; records not kept are counted (`Lost`), the collector waits and the gateway reports it |

## Adding to the query language

`logql/testdata/queries.jsonl` holds 220 queries written from the source of the pinned Studio and MCP server, not captured from a browser. `TestCorpus` runs them and checks the column names. A Studio bump that changes the log SQL needs the corpus updated first.

## Tests

```
go test -race ./internal/logs/...
go test ./internal/app -run Logs
```

The tests use the in-memory source, fixtures for the service lines and a fake journal. `logql` and `collect` have fuzz tests (`fuzz_test.go`).

## Unverified until a Linux CI run shows it

The collector's fixtures come from the services' source and not from captured lines (`tests/linux/logs-capture.sh` captures real ones). `tests/linux/logs-smoke.sh` (job `logs-smoke` in `linux.yml`) checks collection under real units. The following need a real node or a browser:

- whether the pinned pooler artifact writes JSON with `SUPAVISOR_LOG_FORMAT=json`;
- whether stdout entries carry `_SYSTEMD_SLICE`;
- the collector's sandbox: reading the journal, the bind mounts, the `ExecCondition` skip after a rollback, the `PartOf` restart;
- how Studio renders each page with the flags on, and the SQL a browser sends;
- every speed and memory figure (`query/bench_test.go` is a benchmark, not a result).
