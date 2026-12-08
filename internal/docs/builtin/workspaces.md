# Workspace layout and file placement

Rules
- Project and domain docs → plain markdown at the workspace root; indexed into user_data_search.
- Content that stays out of search (cloned repos, bulk data, scratch) → .dni\.
- Skills → .SKILLS\ via the skill tools (tier=workspace); the tools manage it, don't hand-edit.
- set_workspace before working in a workspace: enables its skills and scopes search to it.

Layout
- One folder per workspace: workspaces/<id>/ under the data dir; the id is from workspace_list / workspace_create.
- Dot-prefixed entries are skipped whole by search ingestion — .SKILLS and .dni are invisible to search by design.
- Large content also belongs in .dni/ to keep the ingest walk under its entry cap, so indexed docs keep getting ingested.
