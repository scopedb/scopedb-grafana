# Changelog

## Unreleased

- Upgrade to `goscopedb` v0.10.0 and migrate catalog browsing and query execution to ScopeDB's modern `/v1/catalog` and v0.8 statement APIs (including server-assigned statement IDs, `timeout_seconds`, slim cancellation responses, and chunked result sets).
- Organize the frontend by connection configuration, catalog browsing, and querying.
- Preserve valid catalog selections on reload and retry failed requests from the failed step.
- Show loading and empty states, explain missing timestamp columns, and group generated-query actions with the selected table.
- Clear catalog context on data source changes and show query errors on their matching editor rows.
- Add a local Grafana Compose environment, development commands, and a contributor guide.
