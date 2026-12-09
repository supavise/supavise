# Using Supavise

This guide picks up after the install in the [README](../README.md#get-started). Your Supavise server is called a node, and a second server that joins the first is another node. For server and AWS options in depth, see the [deploy guide](../deploy/README.md).

- [Claim the node and sign in](#claim-the-node-and-sign-in)
- [Create a project and connect an app](#create-a-project-and-connect-an-app)
  - [New tables need a grant](#new-tables-need-a-grant)
- [Use the Supabase CLI](#use-the-supabase-cli)
- [Give an agent or a preview its own branch](#give-an-agent-or-a-preview-its-own-branch)
  - [What a branch starts with, and what a merge brings back](#what-a-branch-starts-with-and-what-a-merge-brings-back)
  - [See what a branch operation did](#see-what-a-branch-operation-did)
- [Build a preview branch from every pull request](#build-a-preview-branch-from-every-pull-request)
- [Connect an AI tool to a project](#connect-an-ai-tool-to-a-project)
- [Sign tokens with JWT signing keys](#sign-tokens-with-jwt-signing-keys)
- [Use the AI Assistant](#use-the-ai-assistant)
- [Check a project with the advisors](#check-a-project-with-the-advisors)
- [Back up and restore](#back-up-and-restore)
- [Move a project from hosted Supabase](#move-a-project-from-hosted-supabase)
- [Move a project off Supavise](#move-a-project-off-supavise)
- [Read a project's logs](#read-a-projects-logs)
  - [What each source holds](#what-each-source-holds)
  - [Who can see what](#who-can-see-what)
  - [Settings, disk and removal](#settings-disk-and-removal)
- [Monitor the node](#monitor-the-node)
- [What the dashboard shows differently](#what-the-dashboard-shows-differently)
- [Read replicas and failover](#read-replicas-and-failover)
- [Updates and maintenance](#updates-and-maintenance)
- [How Supavise compares](#how-supavise-compares)
- [Sizing and cost](#sizing-and-cost)
- [FAQ](#faq)

## Claim the node and sign in

The installer prints the dashboard URL and a one-time claim token, valid for 72 hours. On AWS, the stack outputs give you both. Open `https://api.<domain>/claim`, enter the token to create the first administrator, then sign in to the dashboard at `https://studio.<domain>`.

Invite your team from the organization's **Team** page, or on the server:

```bash
sudo -u supavise supavise users invite dev@example.com --role developer
```

## Create a project and connect an app

Create a project in the dashboard. Copy its publishable key from the project's API key settings, then connect with `supabase-js`:

```js
import { createClient } from '@supabase/supabase-js'

const supabase = createClient('https://<ref>.api.<domain>', '<publishable key>')
```

`<ref>` is the project ID, shown in the dashboard URL and in **Project Settings**. The URL is the only part that differs from supabase.com. Auth, REST, Realtime, Storage and Edge Functions all answer on it.

To serve a project, or a branch, on your own hostname, use **Project Settings**, **General**, **Custom domains**. A short `<name>.api.<domain>` address (a vanity subdomain) has no page in the dashboard: set it with `supabase vanity-subdomains` or the Management API. See the deploy guide's [custom domains](../deploy/README.md#custom-domains-and-vanity-subdomains).

### New tables need a grant

As on hosted Supabase, a table you create in `public` is not reachable through the Data API (REST and GraphQL) until you grant it. If you skip the grant, a request to `/rest/v1/<table>` answers `42501` (permission denied). Grant each role what it needs, then turn on row level security:

```sql
create table public.todos (id bigint generated always as identity primary key, title text not null);
grant select on public.todos to anon;
grant select, insert, update, delete on public.todos to authenticated;
grant all on public.todos to service_role;
alter table public.todos enable row level security;
```

A serial column also needs `grant usage, select on sequence public.todos_id_seq to authenticated;`, and a function that only signed-in users may call through `rpc` needs `revoke execute on function public.my_function() from public, anon;`, because Postgres gives `execute` on a new function to everyone (`public`) and the default privileges below cannot take that away. A migration written this way runs unchanged on hosted Supabase.

**New projects.** A project created from the dashboard follows the **Automatically expose new tables** box, which starts unchecked. `supavise projects create` and `POST /v1/projects` revoke the default grants too. To keep them, check the box, pass `--expose-new-tables`, or send `data_api_revoke_default_privileges: false` to `POST /platform/projects`. Behind the box, Supavise runs this once, after the project's database starts:

```sql
alter default privileges for role postgres in schema public revoke select, insert, update, delete on tables from anon, authenticated, service_role;
alter default privileges for role postgres in schema public revoke usage, select on sequences from anon, authenticated, service_role;
alter default privileges for role postgres in schema public revoke execute on functions from anon, authenticated, service_role;
alter default privileges for role postgres in schema public revoke execute on functions from public;
```

The two function statements remove the grants the image gave new functions for those three roles. They don't make functions private: `public` keeps `execute` on every new function, as on hosted. A branch follows its parent. A restore as a new project follows its backup: if the backup was taken before the node upgraded, the new project gets the revoke at its first pass. A restore in place, from the dashboard or with `supavise backups restore`, follows its backup too. The restored database has the default privileges it had when the backup was taken, and the project's recorded choice is set to match. A backup taken before the node upgraded gets the revoke once, right after the restore. If you rolled the revoke back with SQL and then restore from such a backup, the restore revokes once more, so run your grants again afterward. After the restore, SQL you run keeps its effect.

**Existing projects.** Hosted applies the same change to its existing projects on 2026-10-30. When you upgrade a node, Supavise does it once to every project that has no recorded choice, after the upgrade ends (a project that is paused gets it when it resumes). Tables that exist keep their grants and keep answering. Supavise records the change in the registry, not in your database, so if you roll it back with the SQL below, no restart or later upgrade revokes it again. The change runs on the project's primary; replicas receive it by replication.

To bring the old behavior back, run this as `postgres`. The first block restores the defaults for new objects, the second grants the objects created since the change:

```sql
alter default privileges for role postgres in schema public grant select, insert, update, delete on tables to anon, authenticated, service_role;
alter default privileges for role postgres in schema public grant usage, select on sequences to anon, authenticated, service_role;
alter default privileges for role postgres in schema public grant execute on functions to anon, authenticated, service_role;
alter default privileges for role postgres in schema public grant execute on functions to public;
```

```sql
grant select, insert, update, delete on all tables in schema public to anon, authenticated, service_role;
grant usage, select on all sequences in schema public to anon, authenticated, service_role;
grant execute on all functions in schema public to anon, authenticated, service_role;
```

To keep one table private afterward, run `revoke all on table public.my_table from anon, authenticated, service_role;`. Supavise revokes the defaults for the role `postgres` only: a table created by another role keeps the grants that role's defaults give.

**GraphQL.** Hosted no longer enables `pg_graphql` in new projects, and neither does Supavise. Until you turn it on in **Database**, **Extensions** (or with `create extension pg_graphql;`), `/graphql/v1` answers that it is not enabled. A project that already has the extension keeps it.

**Other creation fields.** `data_api_exposed_schemas` sets the schemas PostgREST serves (default `public` and `graphql_public`). An empty list is the Data API turned off: a node cannot switch PostgREST off, so the project exposes only `graphql_public`, which holds no table. `data_api_use_api_schema: true` creates a schema `api` that the Data API roles may enter and serves it, as the **Switch the default API schema** dialog in the dashboard's Data API settings does by hand.

## Use the Supabase CLI

The Supabase CLI reaches a node through a profile file. Print the profile on the node, then save the output as `supavise-profile.yaml` on your machine:

```bash
sudo -u supavise supavise api profile --format yaml
```

Create an access token in the dashboard, under **Account settings**, **Access Tokens**, then:

```bash
supabase --profile ./supavise-profile.yaml login --token sbp_...
supabase --profile ./supavise-profile.yaml link --project-ref <ref>
supabase --profile ./supavise-profile.yaml db push --remote
supabase --profile ./supavise-profile.yaml functions deploy --use-api
```

These commands are for CLI 3. In CLI 3 a database command such as `db push` works on your local stack unless you add `--remote` (the linked project, or `--remote=<ref>` for another one), and a command that changes a hosted project asks you first. In a script or CI nothing can answer, so add `--yes` to `db push`, `functions deploy`, `secrets set` and the other commands that change the project. `login` saves the `--profile` value as you typed it, so write the profile as an absolute path, or set `SUPABASE_PROFILE` to it, if you run the CLI from other directories. The CLI sends usage events to Supabase unless `DO_NOT_TRACK=1` is set; set it if you don't want that.

## Give an agent or a preview its own branch

A branch is a full project with its own database, keys and URL. Create one with data copied from the parent:

```bash
supabase --profile ./supavise-profile.yaml branches create agent-task-42 --remote=<ref> --with-data
supabase --profile ./supavise-profile.yaml branches get agent-task-42 --remote=<ref>
```

`branches get` prints the branch's connection details. In a script, add `--yes` to `branches create`, `update`, `pause`, `unpause`, `delete` and `disable`. A branch with data needs the Owner or Administrator role; Developers create schema-only branches (leave out `--with-data`). A branch has no lifetime by default, as on hosted: it stays until you delete it (`branches delete`, or **Delete branch** in the dashboard). An administrator can give branches a lifetime with `[branching] default_ttl`, and `supavise branches create --ttl 6h` (run on the node) gives one branch a lifetime; a persistent branch never expires.

A branch that nobody uses is paused to free its memory, 30 minutes by default after its last use (`[branching] idle_pause_after`; `off` disables it). Use is an HTTP request to the branch, a Management API call that ran SQL (the SQL editor, `execute_sql`, a migration) or a database session that is still connected; a `psql -c` that connects and disconnects between two checks, with nothing else going on, is not noticed. The dashboard shows it as paused, and the next HTTP request, database connection or Management API call that runs SQL starts it again: the request waits a few seconds, and a database client may need to connect again. So does a diff, merge, push or reset of the branch (the Review changes page, `supabase branches` and the MCP server's `merge_branch`, `rebase_branch` and `reset_branch`), and a new commit of a pull request, and each counts as use. Only a pause the node made for idleness ends by itself: a branch you paused yourself, a branch scheduled for deletion and a branch stopped because it still carries the production credentials (a branch with data that could not be isolated) stay down until you resume or restore them, and an operation or a commit that meets one fails and says so. Persistent branches and your production project are never paused for idleness. Idle pause saves memory and is not access control: anyone who knows a preview branch's address can wake it with a request that needs no key (an auth link, a function call), so keep the repository of a preview private, or make the branch persistent, if its address must not leak. On a cluster of more than one server nothing is paused this way.

**Delete a branch you might want back.** `DELETE /v1/branches/<id>?force=false`, or `supavise branches delete <branch> --schedule` on the node, pauses the branch and deletes it one hour later by default (`[branching] soft_delete_grace_minutes` sets the wait). Any other delete, `supabase branches delete` included, removes the branch at once. **Restore** on the Branches page, `POST /v1/branches/<id>/restore` or `supavise branches restore <branch>` cancels the deletion and starts the branch. A branch that waits for its deletion holds no place in the branch limits (`[branching] max_per_project`, `max_total`), so a new branch can take its place; Restore then needs a free place again and, when there is none, says so and leaves the branch scheduled. Restore of a branch that is neither scheduled nor paused succeeds and changes nothing. A branch that failed to build still counts until you delete or reset it. A branch that is paused for any reason has **Resume** on its page.

**Give a branch its own hostname.** A branch is a project, so **Project Settings**, **General**, **Custom domains** works on a branch too: it claims, verifies and activates a hostname of the branch's own, and the CNAME points at the branch's `<branch ref>.api.<domain>`. A branch never inherits its parent's hostname, a reset keeps the branch's (the proxy answers 503 with `Retry-After` while the branch is rebuilt), and deleting the branch frees the hostname and its certificate. A vanity name (`supabase vanity-subdomains`) is cheaper for a preview: it needs no certificate of its own when the wildcard covers it. Orders for new certificates count against the server's limit of 25 in 7 days across all projects and branches. A branch with a hostname that has a lifetime raises `branch.expiring` and posts to its `notify_url` a day before it expires.

**In a cluster.** A branch is homed on its parent's server. A branch with data is cloned from the parent's data on disk, so it can only be created or reset on the server that holds the parent: for a parent on another server the API answers 409 and names the server (create the branch without data, or move the project first). A failover of the server does not move branches, which have no replica.

The same branch is one call to `POST /v1/projects/<ref>/branches` with `{"branch_name": "agent-task-42", "with_data": true}`. The Supabase MCP server's branch tools work when you start it with `--api-url https://api.<domain>` and without `--project-ref`.

### What a branch starts with, and what a merge brings back

A branch starts with the parent's schema, its Edge Functions and its saved settings. It does not start with the parent's data (unless you create it with data), its Storage objects, its function secrets or its keys.

- **Schema.** The node replays the parent's migration history into the branch. If the parent has no history because you built everything in the SQL editor, the Table Editor or through `execute_sql`, the node reads the parent's schema (tables, policies, triggers, functions, views, types, extensions, grants), including the policies on `storage.objects` and the triggers on `auth.users` that you added. It runs that schema on the branch and, once that worked, records it as the parent's first migration, named `remote_schema`, without running it on the parent. If it fails on the branch, the parent's history stays empty. The next branch replays the same migration. Custom database roles are not copied, so a grant or policy that names one is left out; the run log lists what was left out.
- **Edge Functions.** Every function deployed on the parent is copied with its settings, so the branch serves it right away. Function secrets are not copied: set them for the branch with `supabase secrets set NAME=value --remote=<branch ref> --yes`, or send `secrets` in the create body.
- **Settings.** The branch starts with the parent's Auth, PostgREST, Storage and Realtime settings and the Postgres settings that do not size the server, less its credentials: it gets no SMTP host, user or password, no SMS provider or token, no OAuth client secret, no captcha secret, no hook secret and no hook that calls an HTTP(S) URL (a hook that runs a function in the branch's own database comes along). Without its secret, an OAuth provider, the captcha and an HTTP hook stay off, and the branch sends no mail or SMS until you set an SMTP server or an SMS provider for it. If Confirm email is on only because the parent has an SMTP server, the branch starts with auto-confirm on (and without "allow unverified email sign-ins"); if you turned Confirm email on yourself, the branch keeps it, and its sign-ups can't send the confirmation mail until you give it an SMTP server. Hosted keeps these secrets per branch too. The branch's `project.settings_copied` event names what was left out, never a value. It gets its own JWT secret, API keys and database password, its own `site_url` and redirect allow list (Auth settings that name the parent's address are left at their defaults, and so are passkeys), and the Postgres sizing of its own compute class. A branch with data defaults to the parent's compute class. A branch without data starts PostgREST on the default schemas and exposes the parent's list after its migrations ran, keeping the schemas that exist on the branch; the run's log names the ones that don't.
- **Update branch** (Studio, the MCP server's `rebase_branch`, or `supavise branches push` on the node) brings the parent's new migrations, the parent's schema changes that never became migrations, and its new or changed Edge Functions into the branch. It keeps what the branch added. If you and the parent changed the same table, the update stops and names it; Edge Functions the parent changed overwrite the branch's copy. A branch that v0.3.x made has no record of the functions it started with, so the update keeps the branch's copy of a function that the parent has in another form and says so in the run log. Add `--force` (`supavise branches push --force`) to take the parent's copy.
- **Merge** (Studio's merge page, the MCP server's `merge_branch`, or `supavise branches merge`) brings the branch's schema changes and Edge Functions into the parent and keeps the branch. On the merge page, Studio shows the SQL the branch changed, records it, and the node runs that SQL on the parent once. The migrations the branch recorded join the parent's history, and their table, index, policy and other schema changes do not run again; whatever else they do (inserting rows, creating a storage bucket, scheduling a cron job, adding a table to a publication) runs right after the SQL, in the same transaction. If the branch changed after Studio recorded the SQL (for example you added a migration), the node ignores that recording and runs the branch's migrations, as the CLI and the MCP server do; open the merge page again to merge changes you made outside migrations. From the CLI or the MCP server, the node runs the branch's migrations that the parent lacks, and changes you made outside migrations are not merged. The merge fails, and changes nothing, when the branch changed since you looked at the diff (refresh the page; `force` does not override this), when production and the branch changed the same table or other object differently, or when both changed the same function. On a branch that v0.3.x made, the merge also stops for a function that the parent has in another form, because the node can't tell who changed it. The error names the function. Use `force` to deploy the branch's copy. A table you rename shows up as a drop and a create: read the diff before you merge it.
- **Reset** (Studio, `reset_branch`, or `supavise branches reset`) rebuilds the branch's database from the migrations it has recorded: the ones it got from the parent and the ones you added. Tables, rows and other changes that never became migrations are gone. If the node cannot read the history of a branch that works, the reset stops before it removes anything; try again, or add `--force` to rebuild the branch from the parent's migrations. `supavise branches reset <branch> --migration-version 0` gives an empty database. The branch keeps its Edge Functions, secrets and settings, and PostgREST's schema list comes back after the replay. A branch that a pull request follows, a preview branch or one you made yourself first, keeps no seed through a reset: the next commit to the pull request applies the repository's seed again if it has one.

### See what a branch operation did

Creating a branch, updating it from its parent, merging it into the parent and resetting it are each one *run* with seven steps (`clone`, `pull`, `health`, `configure`, `migrate`, `seed`, `deploy`). `clone` and `configure` belong to the Git flow, so a run you start from Studio, the CLI or the MCP server shows them as skipped.

- **In Studio.** **View Logs** on the Branches page lists the runs of a branch, with the steps of each and its log. The merge page shows the run of a merge while it works and offers **Close branch** when it succeeded. A merge is listed under the parent project, the other operations under the branch.
- **The branch's status** ends at `FUNCTIONS_DEPLOYED` when the operation worked, and at `MIGRATIONS_FAILED` or `FUNCTIONS_FAILED` when it did not. The reason is in the run's log and in `supavise_detail` of the branch (`GET /v1/projects/<ref>/branches/<name>`). A merge that the histories do not allow (production changed since the branch was made) is accepted by the API and then fails: the `migrate` step is `DEAD` and the log says why.
- **On the node.** `supavise branches runs <branch>` lists the runs, `supavise branches logs <branch> [run-id]` prints a log, and `supavise branches get <branch>` prints why the last operation failed. Through the API the same data is `GET /v1/projects/<ref>/actions`, `.../actions/<run-id>` and `.../actions/<run-id>/logs`.
- **A notification.** `supabase branches update <branch> --notify-url https://example.com/hook --remote=<ref> --yes` makes the node `POST` to that URL when a run ends. The body is the one Supabase documents (`type: "run.completed"`, `data.action_run` with the steps in lowercase and, after a failure, `failure`), plus a `supavise` object with the branch and the outcome. The call carries the [Standard Webhooks](https://www.standardwebhooks.com) headers `webhook-id`, `webhook-timestamp` and `webhook-signature`; verify them with the secret `supavise branches notify-secret` prints (`--rotate` replaces it). The node refuses to call private addresses unless `allow_private_notify_urls` is set in `[branching]`.
- **Merge requests.** **Close merge request** in Studio clears the branch's review mark, and a successful merge clears it too, whether it came from Studio, the CLI or the MCP server.

## Build a preview branch from every pull request

A connected GitHub repository gets a preview branch for each pull request, built from the repository's `supabase` directory (migrations, seed, `config.jsonc`, `config.json` or `config.toml`, Edge Functions) and deleted when the pull request closes. Until the server has a GitHub App of its own, the dashboard shows no GitHub buttons: Supabase's App cannot send webhooks to your server.

1. Create the App once, on the leader, and open the link it prints in a browser that is signed in to GitHub:

   ```bash
   sudo -u supavise supavise github app create --owner my-org   # leave --owner out for your own account
   ```

2. Install the App on your repositories (the page that confirms the App has the link).
3. In Studio, open the project's **Settings**, **Integrations**, **GitHub**, authorize, choose the repository and the working directory, and turn on **Automatic branching**. **Deploy to production** with a production branch makes a push to that branch apply the repository's migrations and Edge Functions to the project.

`https://api.<domain>/hooks/github` must be reachable from GitHub. Open a pull request: the branch appears on the Branches page with its pull request number, the pull request gets a check named `Supabase Preview` and one comment that the server keeps up to date, and each new commit applies only the migrations the branch lacks (the seed runs once, in the first run that gets past the migrations; a branch that the node paused while the pull request sat idle is resumed first; one you paused yourself is not). `[github] max_concurrent_builds` bounds how many branches the node builds at once, and a branch starts without the project's SMTP, SMS and OAuth credentials: `config.toml` gives it a secret of its own with `env(NAME)`. [github-integration.md](github-integration.md) has the options, what `config.toml` sections apply (and the `[remotes]` block that configures a persistent branch), the fork policy and an Actions workflow for a server GitHub cannot reach.

## Connect an AI tool to a project

An MCP client such as Claude Code, Cursor, VS Code, Codex or the Claude desktop connector signs in to your node with OAuth, so you don't create a personal access token. In Studio, open **Connect**, then **MCP**. The panel shows the URL of your node's MCP server:

```
https://api.<domain>/mcp?project_ref=<ref>
```

Add it to your client with the snippet the panel shows. For Claude Code:

```bash
claude mcp add --scope project --transport http supabase "https://api.<domain>/mcp?project_ref=<ref>"
```

Then start `claude`, run `/mcp` and choose **Authenticate**. The client opens Studio's "Authorize API access" page. Sign in to Studio if it asks, pick the organization and approve. The client keeps working with that organization's projects until you revoke it.

- **Who can approve.** Owners and Administrators of the organization. A Developer or Read-only member who opens the link cannot approve.
- **What the client can do.** It acts as the person who approved, in the one organization they picked, with that person's current role: if the role is reduced, the client loses the same rights at once. Each client also asks for scopes (for example `database:read` or `projects:write`), and the page lists them before you approve. A client cannot create organizations, read your profile or call the dashboard's own endpoints.
- **Read-only and narrower sessions.** Add `&read_only=true` to the URL and the client gets no tools that write, and its SQL runs read-only. `&features=docs,database` limits the tools to those feature groups. Leave out `project_ref` and the client works across the organization's projects, with account tools such as `list_projects`.
- **Revoke.** In Studio, open the organization's **OAuth Apps** page, then **Authorized**, and choose **Revoke** next to the client. The client's next call gets a 401, which MCP clients read as the signal to refresh or sign in again. On the server, `sudo -u supavise supavise oauth grants list` shows the grants, and `supavise oauth grants revoke --user <email>` (or `<id>`, `--org`, `--app` or `--all`; `--yes` skips the confirmation) ends them. Removing a user with `supavise users remove` ends theirs.
- **Tokens.** An access token lasts 1 hour. A refresh token lasts 90 days and each use renews it, so a client that you use at least every 90 days doesn't ask you to sign in again. The client refreshes on its own.
- **Your own clients.** Owners and Administrators can publish an app with fixed scopes and a client secret on the **OAuth Apps** page, **Published** tab. Clients that register themselves (all the tools above) are listed under **Authorized** once someone approves them.
- **Personal access tokens still work.** A client that can set a header can send `Authorization: Bearer sbp_…` to the same URL.

- **Tools.** The server runs `@supabase/mcp-server-supabase` 0.21.0. Its Notebooks tools work and save to the same notebooks as Studio's Explorer, and their links open your dashboard. The Feedback group is not offered, because it posts to a Supabase-owned project, and the **Connect** panel hides its checkbox.

Two things to know about the server. Its documentation search, `search_docs`, calls `supabase.com` from your node, as on hosted Supabase. And the `skip_elicitations` option is accepted and ignored, because the endpoint cannot ask the client to confirm a cost.

To turn OAuth sign-in off, set `disable_oauth = true` in the `[api]` section of `/etc/supavise/config.toml` and restart `supavise.service`: the MCP URL, the sign-in endpoints and the OAuth Apps page then stop working, and Studio is no longer given the URL. Personal access tokens and the dashboard keep working. [Design, section 13](design.md#13-oauth-sign-in-and-the-remote-mcp-endpoint) describes how it works.

## Sign tokens with JWT signing keys

A project signs the access tokens of its users with a key of its own, as on hosted Supabase. A new project starts with an RS256 key in use and keeps its JWT secret as a second key that is still trusted, so the `anon` and `service_role` keys keep working and nothing in your app changes. Services check a token against the project's public keys (`/auth/v1/.well-known/jwks.json` lists them), so an app can verify a user's token without the secret. Choose ES256 for new projects with `default_signing_keys = "es256"` under `[projects]` in `config.toml`, or `"legacy"` to keep signing with the JWT secret alone. `supavise projects create --signing-keys es256|rs256|legacy` sets it for one project.

A project that exists before signing keys keeps its tokens as they are. When the node starts on a release that has them, it migrates each project: the JWT secret becomes the key in use, a new ES256 key waits on standby, and no token changes and no service restarts. Set `auto_migrate_signing_keys = false` under `[auth]` to migrate each project yourself, with **Project settings**, **JWT keys**, **Migrate JWT secret** or `supavise projects signing-keys migrate <ref>` (`--all` for every project on the node). A project that migrated and has not rotated yet still renders as it did, so a node that goes back to an older release runs it unchanged; after a rotation, an older release does not know the key in use.

Studio's **Project settings**, **JWT keys** page does the day-to-day work, and the same calls are in the Management API (`/v1/projects/{ref}/config/auth/signing-keys`) and in the CLI:

```bash
sudo -u supavise supavise projects signing-keys list <ref>
sudo -u supavise supavise projects signing-keys create <ref> --algorithm es256   # a key on standby
sudo -u supavise supavise projects signing-keys rotate <ref>                      # the standby key signs from now on
sudo -u supavise supavise projects signing-keys previously-used <ref> <key-id>    # the old key, once it was rotated out
sudo -u supavise supavise projects signing-keys revoke <ref> <key-id>             # nothing trusts it any more
sudo -u supavise supavise projects signing-keys delete <ref> <key-id>             # a revoked key, private half and all
```

A key moves through four states. A key on **standby** is listed in the project's public keys but does not sign. The key **in use** signs. A **previously used** key still verifies, so tokens issued before a rotation stay valid until they expire. A **revoked** key verifies nothing. Rotate by moving the standby key to in use: the old key becomes previously used, and users keep their sessions because refresh tokens do not depend on the key. A project has one standby key at a time. To get a key back, move a previously used or revoked key to standby and rotate. Only a revoked key can be deleted, and the JWT secret's key can never be deleted.

Before you rotate, know what stops working. New tokens carry the new key's signature, so code that checks user tokens with the shared JWT secret (your own backend, a gateway, a function that calls `jose.jwtVerify` with the secret) stops accepting them. Point that code at the project's public keys first. Wait about 20 minutes after you create a standby key, so clients that cache the key list have fetched it, then rotate. Changes to the keys are throttled for 5 minutes (`signing_key_cooldown` under `[auth]`): a second change inside the window is refused with the time you can try again.

Revoking the JWT secret's key is the step with consequences. It needs the legacy `anon` and `service_role` API keys to be off first (**Project settings**, **API keys**, **Legacy API keys**), because they are signed with the secret. After it, every legacy key and every token that carries one stops working, and so does anything that holds one: a `pg_cron` job or a database webhook that calls your project with the `service_role` JWT, a secret in the vault, a function with the key in its code. Search for those and use a secret API key (`sb_secret_...`) first. Wait at least the access-token lifetime plus 15 minutes after the rotation. Once the JWT secret is revoked, `PATCH /platform/projects/{ref}/config/secrets` and **Change legacy JWT secret** are refused, because the secret is a key like the others: a project with signing keys changes it by rotating to a standby key and then revoking the old one.

A key that you already have imports with `--private-jwk-file` (`supabase gen signing-key` writes one) or, for a new project, `supavise projects create --signing-key-file <file>`. Private keys never leave the node's secret store: they are not in the project's public keys, not in an API answer, not in a log or an event, and not in the environment of a service that only verifies. EdDSA keys are refused until the libraries that verify a project's tokens in apps accept them.

A branch gets keys of its own, of the same algorithm as its parent's key in use, and never the parent's private keys: a token of the parent does not open the branch. A project that you restore into a new project gets its own keys the same way. Restoring a project in place brings the data back and leaves its signing keys as they are, so a key that was revoked after the backup stays revoked.

## Build an MCP server for your app

An Edge Function on your project can be the MCP server of your own app, and your users can sign in to it with the project's Supabase Auth, which acts as an OAuth 2.1 authorization server. This is a different server from the one in the previous section: that one connects your coding agent to Supavise, and this one gives your app's users an MCP endpoint at `https://<ref>.api.<domain>/functions/v1/<name>`. The steps follow the Supabase guide [Deploy MCP servers](https://supabase.com/docs/guides/getting-started/byo-mcp).

**A public MCP server works as on hosted Supabase.** Write the function with the MCP TypeScript SDK (`createMcpHandler` from `npm:@modelcontextprotocol/server`), turn off the gateway's JWT check for it (`verify_jwt = false` in `supabase/config.toml`, or `--no-verify-jwt`) and deploy it with `supabase functions deploy`. The proxy passes streamed (SSE) answers on as the function writes them, and it leaves CORS to the function: it does not answer the preflight on `/functions/v1/*` and it keeps the `Access-Control-*` headers the function sets, as the platform does. A function that a browser client such as the MCP Inspector calls must answer `OPTIONS` itself and send `Access-Control-Allow-Origin`, and list `authorization`, `content-type`, `mcp-protocol-version` and `mcp-session-id` in `Access-Control-Allow-Headers`.

**Sign-in through the project's OAuth server works with one limit.** The steps on a Supavise project:

1. Set the project's **Site URL** to the origin of your web app (Studio, **Authentication**, **URL Configuration**). Auth redirects the user to the Site URL plus the authorization path to approve a client, so the Site URL has to be the app that hosts your consent screen. A new project's Site URL is `http://localhost:3000`.
2. Turn on the OAuth server and dynamic client registration (Studio, **Authentication**, **OAuth Server**), and set the authorization path, for example `/oauth/consent`. With the Management API, the same is one call:

   ```bash
   curl -X PATCH "https://api.<domain>/v1/projects/<ref>/config/auth" \
     -H "Authorization: Bearer $SUPABASE_ACCESS_TOKEN" -H "Content-Type: application/json" \
     -d '{"oauth_server_enabled": true, "oauth_server_allow_dynamic_registration": true, "oauth_server_authorization_path": "/oauth/consent"}'
   ```

   Dynamic registration lets any MCP client register itself, so review the registered clients and let your users revoke grants.
3. Host the consent screen at that path in your app (the Supabase Library's OAuth Consent block installs one). It reads the authorization with `supabase.auth.oauth.getAuthorizationDetails(id)` and answers with `approveAuthorization(id)` or `denyAuthorization(id)`; these calls carry the signed-in user's session and your project's key, so they stay protected.
4. Deploy the MCP function. It answers `401` with `WWW-Authenticate: Bearer resource_metadata="<function URL>/oauth-protected-resource"` when a call has no valid bearer, serves that metadata document (RFC 9728) with your project's `https://<ref>.api.<domain>/auth/v1` as the authorization server, and checks the bearer. Read the project's public URL from `SUPABASE_PUBLIC_URL`, which every function on a Supavise node receives (it equals `SUPABASE_URL`).
5. Point the MCP client at the function URL. The client reads the metadata, then your project's discovery document, registers itself, sends the user to your consent screen and calls the function with the access token.

These endpoints answer on your project's address without an `apikey`, as on hosted Supabase: `/auth/v1/oauth/authorize`, `/auth/v1/oauth/clients/register`, `/auth/v1/oauth/token` and `/auth/v1/oauth/userinfo`, and the discovery documents at `/auth/v1/.well-known/oauth-authorization-server` and `/auth/v1/.well-known/openid-configuration`, and, for clients that build the address from the issuer (RFC 8414 and OpenID Connect Discovery), at `/.well-known/oauth-authorization-server/auth/v1` and `/.well-known/openid-configuration/auth/v1`. The consent calls under `/auth/v1/oauth/authorizations/` still need the project's key. A bare `/.well-known/oauth-authorization-server` on a project address answers `404`, as on hosted Supabase. If you serve the project on a custom domain, give `@supabase/server` the authorization server explicitly, because the metadata is built from `SUPABASE_PUBLIC_URL`.

**Verifying the bearer: the project's JWKS in functions.** The Supabase guide verifies the bearer with `withSupabase({ auth: 'user' })` from `@supabase/server`, which checks the token against the project's JWKS, and its `openid` scope hands out ID tokens that need an asymmetric key. A project signs with an asymmetric key once one is in use: a project made on this release starts with one, and a project that was made earlier is migrated when the server starts, but keeps signing with its legacy HS256 secret until you rotate to the new key (see [Sign tokens with JWT signing keys](#sign-tokens-with-jwt-signing-keys)). Each function gets the project's public keys as `SUPABASE_JWKS`, the same document the project serves at `/auth/v1/.well-known/jwks.json`, and `@supabase/server` reads it from there. After you rotate, change a key or revoke one, the node updates the function's environment and replaces its warm workers. Nothing private is in it.

While the project still signs with the legacy secret, a token it signs has no key in the JWKS, so `withSupabase({ auth: 'user' })` rejects it. Until you rotate:

- Skip the `openid` scope; `email` and `profile` work.
- Verify the bearer in the function by asking Auth: `GET <SUPABASE_URL>/auth/v1/user` with `Authorization: Bearer <access token>` and `apikey: <SUPABASE_ANON_KEY>`. Auth accepts the access token of an OAuth client on that endpoint (its code marks this as temporary), and the answer is the user. Use the user's id to scope queries, or create a client with `createClient(SUPABASE_URL, SUPABASE_ANON_KEY, { global: { headers: { Authorization: 'Bearer <token>' } } })` so that row level security applies to the user.
- Or skip `withOAuthProtectedResource()` and `withSupabase()` of `@supabase/server`. The example in `tests/linux/byo-mcp/mcp-server.ts` shows a function that serves the metadata and the challenge itself.

Once an asymmetric key is in use, use `@supabase/server` as the Supabase guide does: `tests/linux/byo-mcp/mcp-server-sk.ts` is that function.

`tests/linux/byo-mcp-smoke.sh` (the `byo-mcp-smoke` job) runs the whole path on a real node: it switches the OAuth server on, registers a client, fetches both discovery documents in both spellings, deploys a public and a signed-in MCP function, calls them over streamable HTTP with a preflight and a streamed answer, completes the PKCE code flow with consent, and calls the signed-in function with the access token. It then migrates the project to JWT signing keys, rotates to an ES256 key and runs the guide's own function (`@supabase/server`'s `withOAuthProtectedResource()` and `withSupabase({ auth: 'user' })`): the OAuth flow with the `openid` scope returns an access token and an ID token that both verify against the project's JWKS, a tool call sees only the user's rows, a token of the legacy secret is refused, and revoking the legacy secret breaks nothing.

## Use the AI Assistant

Studio's AI Assistant and the AI features of the SQL editor (a title for a saved snippet, inline completion, policy and cron suggestions) need a model provider, and a new server has none. Until someone sets one, the Assistant says "AI provider not set" and its box stays closed. You bring the provider: OpenAI, or any service that speaks OpenAI's API, with your own key. Nothing goes to a provider you did not name.

Set it on the server, as the `supavise` user. The key goes in on standard input, so it is not in your shell history or in a process list:

```bash
# OpenAI itself: the key is enough
printf '%s\n' "$OPENAI_API_KEY" | sudo -u supavise supavise studio ai set --api-key-stdin

# a gateway: its URL, the key and the names of its models
printf '%s\n' "$OPENROUTER_API_KEY" | sudo -u supavise supavise studio ai set \
  --base-url https://openrouter.ai/api/v1 --api-key-stdin \
  --model anthropic/claude-sonnet-4.5 --completion-model openai/gpt-4o-mini

# a model on this server with Ollama, which takes no key
sudo -u supavise supavise studio ai set --base-url http://127.0.0.1:11434/v1 --no-api-key --model llama3.1:8b
```

Then check it, from the same server:

```bash
sudo -u supavise supavise studio ai show     # the settings and whether Studio runs with them; the key is not shown
sudo -u supavise supavise studio ai check    # asks the provider for its model list with your key
```

The command restarts Studio if it has to, and the Assistant works as soon as the dashboard reloads. `supavise studio ai set --model X` later changes the model alone; `supavise studio ai clear` removes the provider and the stored key.

- **Which providers.** Any that offers OpenAI's chat completions API at a URL ending in `/v1`: OpenAI, OpenRouter, LiteLLM, Vercel AI Gateway, Azure OpenAI's v1 endpoint, vLLM, Ollama and others. With a `--base-url` Supavise asks for `/chat/completions`, which they all have; for OpenAI itself it keeps Studio's own choice, the newer `/responses` API (`--api responses` makes it explicit).
- **Which models.** Studio asks OpenAI for models by its own names, so with a `--base-url` other than OpenAI's, name yours (`studio ai set` and `studio ai check` warn when you do not, because most gateways do not serve OpenAI's names and every message would fail; skip `--model` only for a gateway that maps those names): `--model` for the Assistant's chat and `--completion-model` for the small calls, which can be a cheaper model (it defaults to `--model`). Studio's model picker then shows your model instead of OpenAI's three. A model that reasons can take `--reasoning-effort low|medium|high`; the default sends none.
- **What the provider is told.** The conversation, and the SQL a person attaches or the Assistant writes, always. How much of the database follows the organization's AI setting, which only an Owner changes (the organization's **General** settings, or the prompt Studio shows the first time someone uses the Assistant):
  - *Disabled*: no database information. The answers are generic.
  - *Schema only*: names of schemas, tables, columns and policies, data types and relationships, but no rows.
  - *Schema and logs*, *Schema, logs and database data*: the Assistant may also pass on logs, and with the last level the rows of the read-only queries it runs. The Assistant's own log tool does not reach a Supavise server (see **What does not work**), so the logs level adds no tool here. Log text that you paste or attach to the chat goes to the provider with the rest of the conversation. The log pages can also start a chat from the rows that you select, and those rows go to the provider whatever this setting is.

  A new organization starts at *Disabled*, as on hosted Supabase. Choose the level you accept for the provider you set: it is your provider that receives it.
- **What does not work.** The Assistant cannot search Supabase's documentation, list a project's extensions, Edge Functions or branches through its own tools, or read advisors and logs, because those tools come from the server's MCP endpoint, which takes OAuth and personal access tokens and not a dashboard session. It runs SQL (with the person's approval), reads policies and reports, can deploy a function and answers from its model otherwise. The legacy documentation chat (`/api/ai/docs`) is not set up.
- **Where the key is.** In a file only the `supavise` user can read, next to `config.toml`, and in Studio's own environment file. It is not in `config.toml`, in any log, in the output of `studio ai show` or in an answer of the Management API, whoever asks: a Developer or Read-only member cannot read it. The requests to the model go from the server, not from a browser, to your provider; none go to OpenAI unless OpenAI is your provider.
- **When it fails.** Studio shows a general error and keeps the provider's message in its log. Run `supavise studio ai check`, then `journalctl -u supavise-studio` and look for "Assistant stream error". A wrong key, a base URL without `/v1`, a model name the provider does not know and a model that rejects `--reasoning-effort` are the usual causes.
- **Turn it off.** `supavise studio ai clear` removes the provider for everyone. To stop the Assistant from seeing a database while keeping it available, an Owner sets the organization to *Disabled*. On a cluster of two servers, set (or clear) the provider on both: it belongs to the server, and the one that leads after a failover needs it. [Deploy, "The AI provider of Studio"](../deploy/README.md#the-ai-provider-of-studio) has the settings.

## Check a project with the advisors

The advisors list problems in a project's schema and settings. Studio shows them under **Advisors**, on the **Security Advisor** and **Performance Advisor** pages, and in the advisor panel of the project home. The Supabase CLI and an MCP client read the same lists:

```bash
supabase --profile ./supavise-profile.yaml db advisors --remote --type security --level warn
```

In an MCP client, ask for `get_advisors` with `type` `security` or `performance`. Every role that can see the project can read the advisors.

Supavise runs the checks when you ask, in the project's own database, as Studio's self-hosted mode does. The checks for what the Data API exposes, such as a table without row level security or a view that runs with its owner's rights, look only at the schemas that the project's Data API serves (the PostgREST setting `db_schema`), so a table in a schema that is not exposed is not reported. Supavise also reports four findings from the Auth settings: leaked password protection off, fewer than two MFA methods, an email OTP that lives longer than an hour, and an Auth connection pool set in connections and not in percent. A new Supavise project starts with an OTP expiry of an hour, as a new hosted project does, so it does not report the third finding; a project that an earlier release created keeps the day it has run on and reports it until you set `mailer_otp_exp` to 3600 or less. The first two findings show on a new project until you turn on leaked password protection and a second MFA method.

- **How fresh.** Supavise keeps a result for 10 seconds. A migration, or a statement that creates, alters or drops something, clears it when it reaches the project through the Management API: Studio's SQL editor and an MCP client's `execute_sql` and `apply_migration` do that. A change over a direct or pooler connection, such as `supabase db push`, shows within 10 seconds. A project runs one check at a time, and a few projects at once, so a burst of changes waits for the check under way and then shares one new check.
- **Time limit.** The checks stop after 30 seconds. If the dashboard answers "took longer than 30 seconds", run them again when the database is less busy.
- **Rules.** If you turn on the **Disable Advisor rules** feature preview in Studio, you can disable a check for the whole project. Owners and Administrators change the rules; everyone reads them. A disabled check leaves the dashboard, the CLI and MCP lists.
- **What is missing.** Hosted Supabase also reports health checks (error rates of the API, Auth, Storage and Edge Functions, and infrastructure alerts). Supavise does not compute them from its logs or metrics, so the checks answer "unavailable", which Studio and the MCP server leave out. The compliance checks (SSL enforcement, connection logging, network restrictions, point-in-time recovery, password policy, backup admin) and the Postgres security-patch check are not reported: they look like hosted's compliance checks, and Supavise has no add-on to key them on.

## Back up and restore

Backups start on their own. Every project archives its write-ahead log (WAL) continuously and takes a nightly base backup, and the same nightly run copies its Storage files and Edge Functions.

Backups go to local disk by default. To keep them off the server, pass `--s3-bucket` and `--s3-region` at install (see the deploy guide's [flags](../deploy/README.md#flags)). The AWS stack uses its own bucket.

**Restore from the dashboard.** Open **Database > Backups > Point in time**, pick a time within the retention window (7 days by default) and confirm. The project shows RESTORING, then returns to normal; anything written after that time is lost. Only Owners and Administrators can restore. The API equivalent is `POST /v1/projects/<ref>/database/backups/restore-pitr`.

**Restore to a new project from the dashboard.** Open **Database > Backups > Restore to new project**, pick a backup or a point in time, name the new project and give it a database password. The dashboard shows the clone as In progress while the server restores it, which takes minutes to hours depending on the size; the new project appears in the same organization when it is done. The copy has the database as of that moment. As on hosted Supabase, it does not carry the source's Storage objects, Edge Functions or Auth settings, and it gets new API keys. One clone of a project runs at a time, and the new project is created on the server that handled the request. Only Owners and Administrators can start one. A server without backups hides the page. If the restart of `supavise` interrupts a clone, the dashboard shows it as Failed; start it again.

**Restore on the server**, in place or as a copy under a new project:

```bash
sudo -u supavise supavise backups list <ref>
sudo -u supavise supavise backups restore <ref> --to 2026-10-06T14:30:00Z --as <newref>   # a copy at that time
sudo -u supavise supavise backups restore <ref> --to latest --force                      # in place
```

Good to know:

- Don't restart `supavise` while a project shows RESTORING.
- A restore needs free disk for a second copy of the project's data. The previous data stays on the server until the project's next successful restore.
- If a restore fails, the project shows RESTORE_FAILED and keeps its original data where possible. Restore again, or pause and resume the project. The [backup docs](../internal/backup/README.md) cover the details.

## Move a project from hosted Supabase

You move a project in five parts: the database (roles, schema, data and Auth users), the files in Storage, the Edge Functions, the settings, and the keys your app holds. The database part uses the three dumps of Supabase's [backup and restore guide](https://supabase.com/docs/guides/platform/migrating-within-supabase/backup-restore), restored through the node's pooler. The hosted project keeps running until you switch your app, so you can rehearse the move on a throwaway project first.

**Before you start**

- On your machine, install the Supabase CLI, Docker (`supabase db dump` runs `pg_dump` in a container), `psql` 17, `jq` and `curl`.
- Run the CLI commands in a directory that holds `supabase/config.jsonc` (`supabase init` creates it in CLI 3.4 and later; `supabase config convert --to toml` makes a `config.toml` instead) with `"major_version": 17` under `"db"`, which is what `init` writes. The dump then runs with Postgres 17 tools, which read hosted projects on Postgres 15 and 17. The node runs Postgres 17.
- Check that your machine can reach port 5432 of the node.
- If a hosted project uses an extension that the node's Postgres doesn't ship, `CREATE EXTENSION` stops the restore. List the extensions on both sides and compare:

  ```bash
  psql "$OLD_DB_URL" --command "select extname from pg_extension order by 1"
  psql "$NEW_DB_URL" --command "select name from pg_available_extensions order by 1"
  ```

- Stop writes to the hosted project before the dump you restore from. Writes made after the dump don't move.

**1. Create the project with your keys**

The commands in this step save credentials of the hosted project in files: its legacy JWT secret, its `anon` and `service_role` keys and, in `api-keys.json`, its `sb_secret_` keys too. Whoever reads them can act as `service_role` on the hosted project. Work in a directory that only you and the `supavise` user can read, and delete it after the create command. The directory is group `supavise` with the setgid bit, so the files in it get that group, and the umask leaves them readable by the group and by no one else:

```bash
KEYS_DIR=$(mktemp -d /tmp/migrate.XXXXXX)
sudo chgrp supavise "$KEYS_DIR" && sudo chmod 2750 "$KEYS_DIR"
cd "$KEYS_DIR" && umask 037
```

If you want your app to keep the `anon` and `service_role` keys it holds, create the project with the hosted project's legacy JWT secret. GoTrue, PostgREST, Realtime and Storage then accept those keys, and users keep their sessions. Copy the secret from **Project settings**, **JWT keys**, **Legacy JWT secret** in the hosted dashboard, or ask the Management API:

<!-- migrate-smoke: jwt-secret -->
```bash
curl -fsS -H "Authorization: Bearer $OLD_TOKEN" "$OLD_API/v1/projects/$OLD_REF/postgrest" | jq -r .jwt_secret > jwt-secret.txt
```

Create the project with the secret, as below. A project that has signing keys (every project made on this release, and every older one after it migrated) can't take another legacy secret afterwards: the dashboard hides **Change legacy JWT secret** and the API refuses it, as on hosted Supabase. A project that is still in legacy mode, created with `--signing-keys legacy`, takes the secret in the dashboard: **Project settings**, **JWT keys**, **Legacy JWT secret**, **Change legacy JWT secret**, **Create my own secret**. The node signs the `anon` and `service_role` keys again with it, so the hosted keys then work only if the project's ref is the hosted one.

If the hosted project has revoked its legacy secret, there is nothing to copy. Create the project without the three key flags below: the node then generates new keys, and your app needs them.

To keep the keys byte for byte, save the two legacy keys in files as well (**Project settings**, **API keys**, **Legacy API keys**, or the API):

<!-- migrate-smoke: legacy-keys -->
```bash
curl -fsS -H "Authorization: Bearer $OLD_TOKEN" "$OLD_API/v1/projects/$OLD_REF/api-keys?reveal=true" > api-keys.json
jq -r '.[] | select(.type == "legacy" and .name == "anon") | .api_key' api-keys.json > anon-key.txt
jq -r '.[] | select(.type == "legacy" and .name == "service_role") | .api_key' api-keys.json > service-role-key.txt
```

Create the project on the node. The command runs as the `supavise` user, which reads the files through the group of the directory. Set `NEW_REF` to the hosted project's ref to give the project the same ref: the proxy then accepts the hosted keys because their `ref` claim names the project. With another ref, only the two key files make the node accept them. Set `NEW_SIZE` to a compute size (`supavise projects sizes` lists them).

<!-- migrate-smoke: create -->
```bash
sudo -u supavise supavise projects create --name "$NEW_NAME" --ref "$NEW_REF" --size "$NEW_SIZE" \
  --jwt-secret-file jwt-secret.txt --anon-key-file anon-key.txt --service-role-key-file service-role-key.txt --show-keys
```

The command prints the new project's database password. The project also has its own publishable and secret keys (`sb_...`), because hosted keys of that kind can't be imported: if your app uses them, switch it to the new ones.

The new project signs new tokens with a key of its own, and the hosted JWT secret stays trusted, so the `anon` and `service_role` keys keep working. Hosted can't export a signing key that it generated, so the access tokens that hosted signed with one stop verifying after the move and users sign in again. To keep them valid until they expire, save the hosted project's keys and trust their public halves on the node (they verify tokens and sign nothing); revoke them afterwards with `supavise projects signing-keys`:

```bash
curl -fsS -H "Authorization: Bearer $OLD_TOKEN" "$OLD_API/v1/projects/$OLD_REF/config/auth/signing-keys" > hosted-signing-keys.json
sudo -u supavise supavise projects create ... --trusted-jwks-file hosted-signing-keys.json   # the create command above, with this flag
```

For a project that exists already, `supavise projects signing-keys trust <ref> --jwks-file hosted-signing-keys.json` adds them.

Delete the files now, with the directory:

```bash
cd - && rm -rf "$KEYS_DIR"
```

**2. Set the connection strings**

Use the session pooler of each side (port 5432). For hosted, copy the string from the **Connect** panel and put in the database password (reset it under **Database settings** if you don't have it). For the node, the user is `postgres.<ref>`:

```bash
export OLD_DB_URL='postgresql://postgres.<hosted ref>:<hosted password>@<hosted pooler host>:5432/postgres'
export NEW_DB_URL='postgresql://postgres.<ref>:<node password>@pooler.<domain>:5432/postgres'
```

**3. Dump and restore the database**

<!-- migrate-smoke: dump -->
```bash
supabase db dump --remote="$OLD_DB_URL" -f roles.sql --role-only
supabase db dump --remote="$OLD_DB_URL" -f schema.sql
supabase db dump --remote="$OLD_DB_URL" -f data.sql --use-copy --data-only -x "storage.buckets_vectors" -x "storage.vector_indexes"
```

<!-- migrate-smoke: restore -->
```bash
sed -i.bak -E '/^(GRANT|REVOKE) .* ON PARAMETER /s/^/-- /' roles.sql
psql --single-transaction --variable ON_ERROR_STOP=1 \
  --command 'alter default privileges in schema public revoke all on tables from anon, authenticated, service_role' \
  --command 'alter default privileges in schema public revoke all on functions from anon, authenticated, service_role' \
  --command 'alter default privileges in schema public revoke all on sequences from anon, authenticated, service_role' \
  --file roles.sql --file schema.sql \
  --command 'SET session_replication_role = replica' \
  --file data.sql --dbname "$NEW_DB_URL"
```

The `sed` command comments out the lines of `roles.sql` that grant privileges on configuration parameters, such as `GRANT SET ON PARAMETER "log_min_messages" TO "supabase_realtime_admin"`. The dump lists them because Supabase's own roles hold them. The `postgres` role can't grant them, so without the command the restore stops with `permission denied for parameter log_min_messages`. Those roles exist on the new project with their grants, so the lines add nothing. The original file stays as `roles.sql.bak`.

The three `alter default privileges` commands keep your access rules. The dump only adds grants: it never takes one away, so the project must not hand out grants that hosted doesn't. A project created with `--expose-new-tables`, or rolled back with the SQL in [New tables need a grant](#new-tables-need-a-grant), gives a new table, function or sequence in `public` `ALL` for `anon`, `authenticated` and `service_role` from its default privileges. There, a table that you locked down on hosted (`revoke all ... from anon`) would be open again through the Data API without the commands. A project created as in step 1 has the `select`, `insert`, `update`, `delete` and `execute` defaults revoked already, and the commands clear what is left of them (`truncate`, `references`, `trigger` and `maintain` on tables, `update` on sequences), so that step 8 finds no grant that hosted doesn't have. The commands run in the restore's transaction, so a failed restore leaves the default privileges as they were. The dump lists the grants of each object and sets the default privileges of your `postgres` role again at its end, so the project ends up with the grants it had on hosted. Step 8 compares them.

The restore runs in one transaction, so a failure leaves the project as it was. Fix the cause and run the restore again. If psql stops, look for the message:

- **`relation "..." does not exist` or `column "..." of relation "..." does not exist`, in the `auth` or `storage` schema.** If you created the project a moment ago, wait until Auth and Storage have set up their schemas and run the restore again. Otherwise the hosted project runs a newer Auth or Storage than the node. Update the node first (`sudo supavise upgrade`), or delete that table's `COPY` block from `data.sql` (down to the `\.` line) and accept that its rows don't move. `sudo -u supavise supavise projects get <ref> --json | jq .versions` shows the node's versions.
- **`permission denied`, on a line that sets an owner to `supabase_admin` or on a `GRANT` to `cli_login_postgres`.** Comment that line out.
- **`permission denied for parameter ...`.** The line is a `GRANT` or `REVOKE` on a configuration parameter that the `sed` command did not match. Comment that line out.
- **Any error in the `supabase_functions` schema.** The hosted project uses Database Webhooks. Turn them on for the new project (**Integrations**, **Database Webhooks**) and run the restore again.

The dumps carry Auth users with their password hashes, identities, MFA factors and refresh tokens, so users sign in with the same passwords and refresh the sessions they have. Supabase's guide also lists optional dumps of the migration history (`--schema supabase_migrations`); they work against the node the same way.

**4. Bring back what the dump leaves out**

The dump creates the `pg_cron` extension but not its jobs. Create the jobs again from the hosted project's list (a job that was switched off comes back switched on):

<!-- migrate-smoke: cron -->
```bash
psql "$OLD_DB_URL" --no-align --tuples-only --command "select case when jobname is null then format('select cron.schedule(%L, %L);', schedule, command) else format('select cron.schedule(%L, %L, %L);', jobname, schedule, command) end from cron.job" > cron-jobs.sql
psql "$NEW_DB_URL" --file cron-jobs.sql
```

Then handle the rest by hand:

- **Passwords of your own login roles.** `roles.sql` creates the roles without passwords. Set each one: `alter role "app_user" with password '<new password>';`.
- **Realtime publications.** `schema.sql` adds tables to `supabase_realtime`. Check **Database**, **Publications** and add what is missing.
- **Triggers and policies you added to `auth` or `storage`.** The dump leaves them out. Supabase's guide recreates them from `supabase db diff --remote --schema auth,storage`, run against the hosted project.
- **Vault secrets and the pgsodium root key.** They don't move. The dumps leave the `vault` and `pgsodium` schemas out, each cluster on the node has its own root key, and the node refuses `PUT /v1/projects/<ref>/pgsodium`, the call that Supabase's guide uses to copy the key. Create the secrets again with `vault.create_secret`.

**5. Copy the settings**

Read the Auth, PostgREST, Storage and Realtime settings from hosted and send them to the node with a personal access token for each side. Do this before you copy the files: the Storage settings hold the largest upload the project accepts (`fileSizeLimit`), which is 50 MiB on a new project. Remove the secrets first: hosted reports them as hashes, which the node would take as new values. Set the secrets again in the dashboard (OAuth client secrets, the SMTP password, hook secrets, the captcha secret and SMS provider keys).

<!-- migrate-smoke: settings -->
```bash
secrets='^(external_.*_secret|hook_.*_secrets|nimbus_oauth_client_secret|security_captcha_secret|sms_messagebird_access_key|sms_textlocal_api_key|sms_twilio_auth_token|sms_twilio_verify_auth_token|sms_vonage_api_secret|smtp_pass|jwt_secret)$'
for path in config/auth postgrest config/storage config/realtime; do
  curl -fsS -H "Authorization: Bearer $OLD_TOKEN" "$OLD_API/v1/projects/$OLD_REF/$path" |
    jq --arg re "$secrets" 'with_entries(select(.key | test($re) | not))' |
    curl -fsS -X PATCH -H "Authorization: Bearer $NEW_TOKEN" -H 'Content-Type: application/json' --data @- "$NEW_API/v1/projects/$NEW_REF/$path" > /dev/null
done
```

The node ignores a setting it doesn't know. If it answers 400, the message names a setting it refuses (for example a hook URL that isn't HTTPS): fix or remove that setting and send again.

**6. Copy the files in Storage**

The restore brought the buckets and the list of objects. Copy the files. This loop reads that list from the new database, downloads each file from the hosted project and uploads it to the node, with its content type and cache control. Set the URLs and the `service_role` keys of both projects first (a hosted URL looks like `https://<hosted ref>.supabase.co`, the node's like `https://<ref>.api.<domain>`):

<!-- migrate-smoke: storage -->
```bash
enc() { jq -rn --arg p "$1" '$p | split("/") | map(@uri) | join("/")'; }
rm -f storage-failed.txt
psql "$NEW_DB_URL" --no-align --tuples-only --field-separator $'\t' --command "select bucket_id, name, coalesce(metadata->>'mimetype', 'application/octet-stream'), coalesce(metadata->>'cacheControl', 'max-age=3600') from storage.objects where metadata is not null order by 1, 2" |
while IFS=$'\t' read -r bucket name mime cache; do
  path="$bucket/$(enc "$name")"
  if curl -fsS "$OLD_URL/storage/v1/object/authenticated/$path" -H "apikey: $OLD_KEY" -H "Authorization: Bearer $OLD_KEY" |
    curl -fsS -o /dev/null -X POST "$NEW_URL/storage/v1/object/$path" -H "apikey: $NEW_KEY" -H "Authorization: Bearer $NEW_KEY" \
      -H "x-upsert: true" -H "Content-Type: $mime" -H "Cache-Control: $cache" --data-binary @-; then
    echo "copied $bucket/$name"
  else
    echo "$bucket/$name" >> storage-failed.txt
  fi
done
if [ -s storage-failed.txt ]; then echo "Not copied:"; cat storage-failed.txt; false; fi
```

The loop goes on after an object fails and lists the failures at the end. If an upload answers 413, the object is larger than the project's `fileSizeLimit`: check that step 5 copied the Storage settings, raise the limit if the hosted value is lower than the object, and run the loop again (it copies every object once more). An object name with a tab or a line break breaks the loop, and curl holds one object in memory while it uploads. For a large bucket, the script in Supabase's guide, which works against both URLs, copies in batches.

**7. Deploy the Edge Functions and set the secrets**

Download each function from the hosted project (after `supabase login` with a hosted token) and deploy it to the node with the profile and token from [Use the Supabase CLI](#use-the-supabase-cli):

```bash
supabase functions list --remote=<hosted ref>
supabase functions download <slug> --remote=<hosted ref>
supabase --profile ./supavise-profile.yaml functions deploy --use-api --remote=<ref> --yes
```

The download doesn't include import maps or `deno.json`, so add them back. Set `verify_jwt` for each function in `supabase/config.jsonc` (`"functions": {"<slug>": {"verify_jwt": true}}`, or `[functions.<slug>]` in `config.toml`) before you deploy, because the download doesn't carry it either. Secret values can't be read from hosted: `supabase secrets list` shows names only. Set each value again:

```bash
supabase --profile ./supavise-profile.yaml secrets set --env-file ./prod.env --remote=<ref> --yes
```

**8. Check, then switch your app**

Compare the grants of `anon`, `authenticated`, `service_role` and `PUBLIC` (shown as `-`) on the tables, views, sequences and functions of `public`. The command prints nothing when both projects agree. A line that starts with `<` is a grant that only the first project has, and one that starts with `>` a grant that only the second has: fix the difference with `grant` or `revoke`.

<!-- migrate-smoke: grants -->
```bash
grants="select format('%s %s %s %s', kind, name, grantee, privilege) from (
  select 'table' as kind, c.oid::regclass::text as name, a.grantee::regrole::text as grantee, a.privilege_type as privilege
  from pg_class c join pg_namespace n on n.oid = c.relnamespace, aclexplode(c.relacl) a
  where n.nspname = 'public' and c.relkind in ('r', 'p', 'v', 'm', 'f', 'S')
    and not exists (select 1 from pg_depend d where d.classid = 'pg_class'::regclass and d.objid = c.oid and d.deptype = 'e')
  union all
  select 'function', p.oid::regprocedure::text, a.grantee::regrole::text, a.privilege_type
  from pg_proc p join pg_namespace n on n.oid = p.pronamespace, aclexplode(p.proacl) a
  where n.nspname = 'public'
    and not exists (select 1 from pg_depend d where d.classid = 'pg_proc'::regclass and d.objid = p.oid and d.deptype = 'e')
) g where grantee in ('anon', 'authenticated', 'service_role', '-') order by 1"
psql "$OLD_DB_URL" --no-align --tuples-only --command "$grants" > grants-old.txt
psql "$NEW_DB_URL" --no-align --tuples-only --command "$grants" > grants-new.txt
diff grants-old.txt grants-new.txt
```

Then compare row counts, sign in as a user and read a table with RLS as your app does (`ANON_KEY` is the anon key your app holds):

```bash
psql "$NEW_DB_URL" --command "select count(*) from auth.users"
curl -fsS "$NEW_URL/auth/v1/token?grant_type=password" -H "apikey: $ANON_KEY" -H 'Content-Type: application/json' -d '{"email":"<user email>","password":"<password>"}' | jq .user.email
curl -fsS "$NEW_URL/rest/v1/<table>?select=id&limit=1" -H "apikey: $ANON_KEY" -H "Authorization: Bearer $ANON_KEY"
```

Then change the URL in your app to `https://<ref>.api.<domain>`. If you serve the node's project on the same hostname your app already uses (see [custom domains](../deploy/README.md#custom-domains-and-vanity-subdomains)), you change DNS instead and the app needs no change.

What doesn't move, in short: the `sb_` keys, Vault secrets and the pgsodium key, passwords of your own login roles, secret values, and the access tokens that hosted signed with an asymmetric key. Those tokens fail on the node and users sign in again, while their refresh tokens keep working.

## Move a project off Supavise

Hosted Supabase, or any Postgres 17, takes a Supavise project the same way: you dump through the node's pooler and restore into the new database. Follow [the steps above](#move-a-project-from-hosted-supabase) with the two sides swapped: `OLD_DB_URL` is the node's connection string (`postgres.<ref>` on `pooler.<domain>:5432`) and `NEW_DB_URL` the new project's. The dump commands, the restore, the pg_cron step, the grants comparison and the Storage loop are the same.

- **Keys.** Hosted can't import keys. If you want users' access tokens that the node signed with its JWT secret (HS256) to stay valid, set the node's JWT secret on the new hosted project (**Project settings**, **JWT keys**, **Change legacy JWT secret**, **Create my own secret**; read the node's secret with `supavise projects get <ref> --show-keys`). Hosted then signs new `anon` and `service_role` keys, and your app needs them. Tokens that the node signed with a signing key can't move: users sign in again.
- **Edge Functions.** Download each function from the node with the profile (`supabase --profile ./supavise-profile.yaml functions download <slug> --remote=<ref>`), then deploy it to the hosted project. The node never returns secret values: `supabase secrets list` shows digests, so set the values again from your own records.
- **Settings.** Use the loop in step 5 the other way round. The node reports the same hashes for secrets, so the same filter applies.
- **Vault and pgsodium.** The dumps leave them out. `GET /v1/projects/<ref>/pgsodium` returns the node project's root key if you need to decrypt data that you export yourself.
- **Auth and Storage versions.** If the restore stops on an `auth` or `storage` table or column that the new project lacks, the node runs a newer version than the target. Fix it as in step 3.

## Read a project's logs

Studio's log pages and the MCP server's log tools show a project's recent logs, and `supavise logs` on the server reads the system journal. Each Supavise server keeps its own copy of the logs, 28 days and up to 10 GiB by default.

**In the dashboard.** Open **Logs** in a project for the combined view, the page of each service or the Logs Explorer. A function's **Logs** tab and its overview chart show the requests that reached the function. The Supabase MCP server's log tools and `GET /v1/projects/<ref>/analytics/endpoints/logs` read the same records.

Queries use the ClickHouse form of SQL that Studio sends. Supavise reads a subset of it, over one table named `logs`, with the columns `id`, `timestamp`, `event_message`, `source`, `severity_text` and `log_attributes`. It has no joins, subqueries, CTEs or `SELECT *`, and it does not read BigQuery SQL. No query runs in a database. For example, in the Logs Explorer:

```sql
select timestamp, event_message, log_attributes['response.status_code'] as status
from logs
where source = 'edge_logs'
order by timestamp desc
limit 20
```

A query that lists rows returns 100 rows unless you write a `LIMIT`, and at most 1000 (a page can run a little over, so that it ends on a whole millisecond). A query that groups or counts has no row limit, and answers with an error instead of a partial result when it makes more than 20,000 groups or would need too much memory. A server runs a few log queries at a time; when it cannot take another, the page says the log queries are busy.

One query reads at most 1,000,000 records or 512 MiB of stored lines of the time range, and runs for at most 20 seconds. When a count or a chart reaches one of these, it answers with an error that says to narrow the time range or the filter; lines outside the range do not count against the bounds. A list of rows that reaches one stops early instead: it holds the newest matches, back to a time it states, and does not look further. The `notice` field of the answer of `GET /v1/projects/<ref>/analytics/endpoints/logs` says so, beside the rows, with that time. Studio shows no notice, so a list that is shorter than expected may have stopped there: narrow the range to be sure.

When a page cannot give a true answer, it shows an error that says why and names `supavise logs <ref>`. This covers a source that Supavise does not collect, a collector that is not running, and the project's own server not answering. An error replaces the rows in Studio.

**On the server.**

```bash
sudo supavise logs <ref>                                  # the last 100 lines of everything the project writes
sudo supavise logs <ref> --service postgres -n 500        # one service: postgres, auth, rest, realtime, storage, pooler, functions
sudo supavise logs <ref> --since 1h                       # an age (30m, 2h, 1d) or a time (2026-10-10T12:00:00Z)
sudo supavise logs <ref> -f                               # keep printing new lines
```

The command reads the systemd journal, so run it with `sudo`, on the server that hosts the project (on a cluster, the dashboard's message names the node). A project's Postgres, Auth and REST units log under their own names. Realtime, Storage, the pooler and the Edge Runtime serve every project, so the command shows only their lines that mention the project's ref. The journal holds lines that the dashboard does not, such as the Realtime service's own log. `supavise functions logs --all` prints the whole Edge Runtime log, with what functions write to the console. Use `supavise logs system` for the dashboard's own Postgres and Auth, which the dashboard's log pages do not show.

### What each source holds

| Source (`source = ...`) | Holds | Read from |
|---|---|---|
| `edge_logs` | Requests to the project's API address, its replica addresses and its load balancer, refused ones included: method, host, path, query, status, error code, time taken, request id, client address, user agent, referer (without its query), the kind, role and id of the key and, for a token that verifies, its subject, role and session | The server's proxy |
| `function_edge_logs` | One row for each request to a deployed Edge Function | The server's proxy |
| `realtime_logs` | Requests to `/realtime/v1`, with messages that start `gateway:`. A WebSocket appears when it closes | The server's proxy |
| `postgres_logs` | What Postgres logs. With the default `log_statement = 'ddl'` a statement that is not DDL appears only when something else logs it, such as an error | The journal |
| `auth_logs` | Failed requests, warnings and errors of Auth. Successful requests need `auth_level = "info"` | The journal |
| `postgrest_logs` | Requests that PostgREST logs at its level (failed ones) and its server messages | The journal |
| `storage_logs` | Storage's lines about the project; at its level, mostly failed requests | The journal |
| `supavisor_logs` | The connection pooler's lines about the project | The journal |

Successful REST and Storage requests are in `edge_logs`, not in the pages of those services.

Supavise does not collect:

- What Edge Functions print to the console (`function_logs`). Those lines don't say which project wrote them.
- The Realtime service's own log. Its lines are unescaped text, so a value from a client could pass as another project's line.
- The Auth audit log (`auth_audit_logs`), the Auth usage metrics, the Reports that send BigQuery SQL, project metrics, the "last used" column of API keys, log drains and branch action logs in this view.

Some columns that hosted fills stay empty: country, cache status, and the SQLSTATE and application name of a Postgres entry. The CPU and memory cards of a function's overview read 0, because Supavise does not measure them; Studio draws a missing value as zero.

### Who can see what

Every role that can see a project can read its logs. A project-scoped role reads the logs of its projects only. A personal access token or an OAuth app reads them when its permissions include analytics reads, and the role of its owner decides what is withheld.

Logs can hold client addresses, email addresses and SQL. Treat read access to logs as access to that data.

- **Statements are withheld from Read-only.** A caller who cannot read the project's `service_role` key and JWT secret sees Postgres errors, but the statement text, its context and bound parameters are replaced by `[statement withheld]` or left out. An error message or its detail can still quote values, for example the whole row that broke a constraint.
- **Secrets are removed, as far as Supavise can recognize them.** Before a record is stored, Supavise removes API keys, JWTs, bearer tokens, password verifiers, passwords in connection strings and URLs, and the values of query parameters with names such as `token` or `password`. For Auth, Realtime and Functions it keeps only the names of query parameters. When a statement speaks of a password, secret, token or similar, Supavise removes every string in it. Before a query reads a record, Supavise also replaces the project's own keys, JWT secret and signing keys, database passwords and saved SMTP and OAuth secrets of 16 characters or more. This is best effort: a secret in a shape that Supavise does not know, or split across two journal entries, can survive. Storage does not give its S3 access key secrets out again, so those are not matched by value.
- **Not stored:** the `Authorization`, `apikey` and `Cookie` headers, the other request headers except those that the `edge_logs` row above names, and request and response bodies.

**Treat log text as untrusted.** Anyone who knows a project's address can create rows in `edge_logs`, `function_edge_logs` and `realtime_logs`, and a flood of requests can push older rows of these three out of the project's size limit. The service logs have a separate limit, so requests do not push them out. Rows of `supavisor_logs` carry user names that a client chose, and anyone who knows a project's ref can create them. The other service logs also quote what clients send, such as paths, email addresses and SQL. Keep that in mind before you let an AI tool act on what it reads in a log.

Each project may record 200 requests a second (1000 at once) in the proxy, and each service of a project 200 lines a second (5000 at once). Above that, records are dropped and a warning row says how many. journald also limits each unit before Supavise reads it, so one busy project in a shared service such as Storage can cause lines of others to be lost.

### Settings, disk and removal

Logs are on by default. Set them per server in `/etc/supavise/config.toml`, then restart Supavise with `sudo systemctl restart supavise` (a restart drops requests for a few seconds):

```toml
[logs]                    # this server only; set it on each server of a cluster
enabled        = true     # false: collect nothing
retention_days = 28       # 1 to 90
max_project_mb = 1024     # per project, at least 64: half for requests, half for service logs
max_total_mb   = 10240    # per server, at least 64, split the same way
auth_level     = "warn"   # "info" also logs successful Auth requests
```

Environment variables override the file (`SUPAVISE_LOGS_ENABLED`, `SUPAVISE_LOGS_RETENTION_DAYS` and so on).

- **`enabled = false`** stops collection. The log pages then say that Supavise does not collect logs and name `supavise logs`. Records written earlier still expire.
- **Changing `enabled`** restarts the connection pooler on that server, which drops every pooled connection (ports 5432 and 6543). The pooler writes JSON while logs are on.
- **`auth_level = "info"`** adds the email addresses and client addresses of successful requests to the journal and the log store, and restarts the Auth service of each project when Supavise next writes its service files. The dashboard's own Auth stays at `warn`.
- **Disk.** The records are in `/var/lib/supavise/logstore`, so they use disk beside the journal. The limits count each file as at least one 4 KiB block, so that many projects with little to log do not pass them unseen, and a limit can still be passed by the size of the files that are open. When free disk space falls below 1 GiB or 5% of the disk, whichever is more, Supavise deletes the oldest records of the server to make room and keeps the newest, down to 64 MiB of them. If it still cannot keep a record, the log pages say that free disk space is too low, the collector waits instead of moving on in the journal (it reads those lines when there is room), and request records are dropped. A log write that fails does not fail a request.
- **The first read.** When the collector starts to follow the journal, at the upgrade or after `enabled = false`, it follows from that moment, and a second read, beside it, goes back through the journal as far as the retention (28 days by default), if the journal still holds that much, so service lines written before then are stored too. That read starts with the oldest lines: until it ends, which can take a while on a busy journal, a query over an earlier time range may find only part of its lines. A collector that was stopped for more than ten minutes reads what it missed the same way. The collector also waits, after it starts, until the daemon has written its control file: a file left from before is not trusted. Requests are recorded only while logs are on.
- **Backups.** Supavise does not back up logs or send them anywhere. A snapshot or image of the disk includes them. On an AWS stack, the daily and final snapshots of the data volume hold the logs of their moment, past the retention time and after you delete a project.
- **Deleted projects.** A deleted project's logs can't be queried. The files are removed about an hour after the last write. A server that was removed from a cluster, or that is disconnected, keeps its files.

**The journal reader.** `supavise system converge` creates a system user, `supavise-logs`, and a unit, `supavise-logs.service`, that runs as that user. It is the one account of Supavise that is in the `systemd-journal` group. The group lets it read the whole system journal of the host; the unit keeps only the lines of Supavise's services, has no network, and cannot read `/etc/supavise` or project data. The daemon, which serves the internet, is not in that group. The log collection of service logs needs systemd.

**On a cluster.** Each server collects what runs or arrives on it, and the leader asks the others when you query. These gaps apply:

- A fenced or disconnected server leaves its records out. You see an error if the server that hosts the project does not answer and you ask for its Postgres, Auth or REST logs, and nothing else matched or you asked for those sources alone. Otherwise the rows appear without a notice.
- A server on an older release does not answer. A follower with a project of its own running can't be upgraded (see [Updates and maintenance](#updates-and-maintenance)), so it collects nothing until you move the project.
- The log pages follow the leader's `enabled` setting. A server with logs off collects nothing and adds nothing to the leader's answer.
- `supavise node rm` loses the removed server's logs.
- Each row has the time of the server that recorded it.

Behind a load balancer or another proxy, the client address in `edge_logs` is that proxy's address. Auth rows don't appear in the request timeline of the combined view, because Auth does not log the proxy's request id.

**Going back to a release without logs.** `supavise rollback` restarts the connection pooler once (not if logs were off) and leaves `/var/lib/supavise/logstore` in place. Nothing prunes it there, and it can hold client addresses, email addresses and statements, also of projects that you delete later. Delete the directory by hand when you no longer want it. The `supavise-logs` user and unit file stay. If you run `supavise update config` on the older release, it rewrites `config.toml` without the `[logs]` section, so a later upgrade starts with logs on again.

## Monitor the node

```bash
sudo -u supavise supavise status   # one verdict for the node and every project
curl https://api.<domain>/healthz  # for an uptime monitor; reveals nothing else
```

To read what a project's services log, see [Read a project's logs](#read-a-projects-logs).

Add an `[alerts]` section to `/etc/supavise/config.toml` to get a webhook or email when a backup fails, disk runs low, the server's memory runs low, a project's disk quota is nearly full, a project turns unhealthy, a certificate nears expiry, an update is available, or an upgrade starts, succeeds or fails. With a second server you also get one when a replica is unhealthy or lags, a server stops answering, a failover starts, ends or fails, or a server is fenced. Before planned work, `supavise maintenance announce` shows a notice in the dashboard. The deploy guide's [health and alerts](../deploy/README.md#health-alerts-and-maintenance-notices) section has the details.

Studio's **Observability > Database** report, its overview cards and the **Compute and Disk** page show what each project uses: CPU, memory, connections, disk size, and the block reads and writes of Postgres. The server measures them once a minute and keeps the minutes of the last 3 days and the hours of the last 92. CPU is a share of the project's CPU quota, and memory is measured against its limit. When a project uses 80% of its disk quota or its CPU quota, or 85% of its memory limit, Studio shows its usual warning above the project; at 90% (95% for memory) the warning is critical. The charts of network traffic, the disk I/O budget, memory commitment, PgBouncer and Realtime have no source on a Supavise server and stay at zero. [`internal/metrics`](../internal/metrics/README.md) has the full list.

A server can run out of memory while every project is under its own limit, because the limits add up to more than the memory (`[compute] overcommit`). You get a `memory_low` alert when under 10% of the memory is available, or when programs wait for memory while under 30% is available (`[health] memory_low_percent` sets the percentage; half of it is critical). When a project's disk quota is 80% used, and again at 90%, you get `project_disk_high`. Raise the disk size in Studio under **Settings > Compute and Disk**, or delete data. In a cluster, each server alerts for the projects it runs, so set `[alerts]` destinations on every server. After a restart of the daemon or a reboot, an alert that is open stays open for up to 10 minutes while the project starts and is measured again, instead of ending and being raised a second time. When the kernel kills a process of a project for lack of memory, Studio shows a critical memory warning for that project for 15 minutes. The server sees the kill in the project's counters or, when systemd restarted the service after it, in a restart that coincides with the kernel's count for all projects. The second case is an estimate: a project that restarts in the minute when another project lost a process shows the warning too. Anyone who can restart a project (Developers can) can therefore learn from its warning that some project on the server lost a process, but not which one.

## What the dashboard shows differently

Studio is the real hosted dashboard. Where a page depends on something a server does not have, it says so instead of showing an empty list or a success that did nothing.

- **The AI Assistant.** It needs a model provider that you set on the server; until then it says so. See [Use the AI Assistant](#use-the-ai-assistant).
- **Logs and Reports.** The log pages show what [Read a project's logs](#read-a-projects-logs) describes, and say so for a source that Supavise does not collect. Reports that read logs are not answered: some show an error that points to `supavise logs <ref>`, and the Auth, Edge Functions and some other report charts have no way to show an error and stay empty.
- **Requests on the project home.** The chart counts the requests that the server's proxy served to the project's REST, Auth, Storage and Realtime APIs, by minute, hour or day. The counts live in memory: they start at zero when `supavise` restarts, and on a two-server cluster they leave out the requests that the second server served.
- **Database Webhooks.** Select **Enable webhooks** to create the `supabase_functions` schema and turn on `pg_net`. If you created a schema with that name yourself, the button fails with a message: drop or rename your schema first. Webhooks you create after that send an HTTP request when a row is inserted, updated or deleted, as you chose; the response is in `net._http_response`. A branch created with data cannot send those requests to the network unless it was created with `--allow-egress`.
- **Audit logs.** **Organization settings > Audit Logs** lists the requests that changed something in the organization: when, who (email, and whether it was a dashboard session, a personal access token or an OAuth app), from which address, the route and the status. **Account > Audit Logs** lists your own. Reads, the SQL editor, saved snippets, log queries and other calls that only read are not recorded, and neither are request bodies, so a password or a key never lands in the log. A refused request is recorded too; it is in the organization's log when the person who made it is a member, and in their own Account page otherwise. On a cluster, the address of a request that went through a follower can read `127.0.0.1` when Edge Functions are enabled. The server keeps 90 days (`audit_retention_days` under `[api]` in `/etc/supavise/config.toml`); a page covers at most 62 days and shows the newest 5000 events. A member who is scoped to one project cannot open the organization's page.
- **Image transformation.** Storage's **Enable image transformation** switch is refused with a message, because the server does not run the image service (imgproxy) that resizes images. Leave `[storage.image_transformation] enabled` (`"storage": {"image_transformation": {"enabled": false}}` in `config.jsonc`) at `false` in your config file, or leave it out. A file that says `true` (the default file of some CLI versions does, and so can a file written for a hosted project) makes `supabase config push` stop at that setting with the message. A GitHub preview branch or production skips the setting and names it in the run's log, and the rest of the file applies.
- **Settings the server cannot honor.** **Auth > Multi-factor > Allow low AAL** and similar switches that have no equivalent in a node's GoTrue are refused with a message when you change them, where they used to save and snap back. **Auth > Audit Logs > Disable Postgres writes** is kept and applied to GoTrue. **Auth > Emails > Reset to default** restores the default template and keeps the rest of the settings. **Auth > Users > Remove MFA factors** removes the user's factors. Changing the email address of a dashboard account, deleting an account, the organization's legal documents, the transfer of a project and the storage archive and backup download of a paused project are hidden or refused with a message; **Organization settings > SSO** is shown.
- **GitHub.** The GitHub card, the Connections row of your account preferences and "Sync with a GitHub branch" appear only when the server has a GitHub App (see [Build a preview branch from every pull request](#build-a-preview-branch-from-every-pull-request)).
- **Features a server cannot offer.** Iceberg and vector buckets in Storage are hidden. SSL enforcement shows as unavailable. Adding a Third-party Auth provider and sending feedback are refused with a message. JWT signing keys work as on hosted (see [Sign tokens with JWT signing keys](#sign-tokens-with-jwt-signing-keys)). A project in legacy mode changes its JWT secret under **Project settings**, **JWT keys**, **Legacy JWT secret**; any project rotates its secret together with the API keys with `sudo -u supavise supavise projects rotate-keys <ref>` until the JWT secret's key is revoked. The read replicas of the project take the new secret and the new keys too (see "Do read replicas follow a change of the JWT secret?").

## Read replicas and failover

A second Supavise server gives a project a read replica, a place to move the project to, and a standby of the registry that can take over. Both servers need an S3-compatible backup bucket, because the second server reads its first copy from it: pass `--s3-bucket` at install (see the deploy guide's [flags](../deploy/README.md#flags)). A replica always lives on a server other than the project's own. On AWS, make the second server with `supavise-aws-deploy.sh replica` ([Add a replica server](../deploy/README.md#add-a-replica-server)).

**Join a second server.** On the first server (the leader), create a one-time token and save it in a file. Copy the file to the new server as `/root/join-token` with mode 0600, and install there with it:

```bash
# on the leader
(umask 077; sudo -u supavise supavise node token --region eu-west-1 > join-token)
# on the new server
curl -fsSL https://github.com/supavise/supavise/releases/latest/download/install.sh | sudo bash -s -- --join-token-file /root/join-token
# on the leader: the new node is joining, then active
sudo -u supavise supavise node ls
```

The servers talk over TCP port 7443, so open it between them. `--region` is the region that Studio shows for the new server's replicas. The token works once and expires after an hour.

**Add a replica.** In Studio, open **Project Settings**, **Infrastructure**, then **Add read replica**, and pick the new server's region. The button needs a project of size Small or larger. The same from the leader's shell:

```bash
sudo -u supavise supavise replicas add <ref> --region eu-west-1
sudo -u supavise supavise replicas ls          # the setup step, status and lag
```

To give every project a replica on every other server, set `[replicas] default = "all"` in the leader's `/etc/supavise/config.toml`. That roughly doubles the footprint of the cluster.

**Use it.** A replica answers reads at `https://<identifier>.api.<domain>/rest/v1`, with the project's own keys, and through the pooler as the user `postgres.<identifier>`. Studio lists both next to the primary. `https://<ref>-lb.api.<domain>` is a load balancer that sends reads (`GET` and `HEAD` on `/rest/v1`) to the nearest healthy database and everything else to the primary. Point a latency-routed DNS record at each server to spread reads; a name that resolves to the primary's server answers from the primary. [Read replicas reference](reference/replicas.md#names-and-ports) has the names.

**Switch over or fail over.** A switchover is planned and loses nothing. A failover follows a failure and loses at most what the replica had not received. Run each command with `--dry-run` first: it prints every precondition and changes nothing.

```bash
sudo -u supavise supavise projects failover <ref> --dry-run     # on the leader: one project
sudo -u supavise supavise failover --dry-run                    # on the server that should lead: the whole server
```

A project move needs a replica of that project. A server move needs one for every project, and Storage on S3 (`supavise storage migrate --to s3`, in the deploy guide's [Storage on S3](../deploy/README.md#storage-on-s3)). When the old primary is alive the move stops it cleanly and it follows as a replica, so moving back is the same command on the other server. When it is dead, the survivor fences it first. On AWS, `[failover] fencing = "aws"` stops the old instance and takes its Elastic IP. Elsewhere, set `fence_command` or pass `--old-primary-is-down`, which states that the old server cannot write. A server that returns after a failover starts no database until `sudo supavise node rejoin` rebuilds it.

By default every move is yours to start. `[failover] mode = "project"` or `"server"` lets the servers act on their own, on AWS only. The [reference](reference/replicas.md#failover) lists what a move does, the data a failure can cost and the failure matrix.

## How Supavise compares

| | Self-hosted Supabase (Docker Compose) | Supavise | Hosted Supabase |
|---|---|---|---|
| Projects | One per stack | Many per server, about 20 on an 8 GB server | Managed for you; each project gets its own Postgres instance |
| Organizations | One | Many, each with its own members and projects | Many |
| Dashboard | Studio for a single project | Supabase Studio in its hosted, multi-project mode | Supabase Studio |
| Management API and `supabase link` | Not available | Yes: the parts that Studio, the Supabase CLI and the MCP server call | Yes |
| Remote MCP server with OAuth sign-in | No OAuth: the stack's MCP route stays closed to outside connections until you open it | Yes, at `api.<domain>/mcp`, one organization per sign-in | Yes |
| AI Assistant | Optional: add your own OpenAI API key to the stack's environment file (`OPENAI_API_KEY`) | Yes, with a provider and key you bring: `supavise studio ai set` takes OpenAI or any OpenAI-compatible API (OpenRouter, LiteLLM, Vercel AI Gateway, Azure OpenAI's v1 endpoint, vLLM, Ollama) and your model names. Documentation search, advisors and logs are not available to it ([details](#use-the-ai-assistant)) | Yes; sending database information to the model provider is an opt-in setting of the organization |
| Logs pages | Logflare and Vector, with an override file | Yes, without Logflare: requests and the logs of Postgres, Auth, REST, Storage and the pooler, kept on the server for 28 days by default. No Edge Function console output, Reports or log drains ([details](#read-a-projects-logs)) | Yes |
| Branching | Not available | Yes, as on hosted: a branch starts with its parent's schema, Edge Functions and saved settings (and its data, if you ask). A merge page in the dashboard shows the schema diff, and update, reset, delete and restore work. Each operation is a recorded run with logs, and `notify_url` gets a signed webhook. On a single server, a branch that nobody uses pauses and wakes on the next request ([details](#give-an-agent-or-a-preview-its-own-branch)) | Yes, schema-only or with data, with persistent branches |
| GitHub integration | Not available: it builds branches, which this setup lacks | Yes, through a GitHub App that you create on your own server (`supavise github app create`). Each pull request gets a preview branch, a `Supabase Preview` check and one comment, and with Deploy to production on, a push to the production branch deploys migrations and Edge Functions. GitHub must reach `api.<domain>/hooks/github`; for a server it can't reach, use an Actions workflow ([details](#build-a-preview-branch-from-every-pull-request)) | Yes, through Supabase's own GitHub App |
| Security and Performance Advisors | Studio's advisor pages for its one project; `supabase db advisors --remote=<url>` checks a database by its URL | Yes: Studio, `supabase db advisors --remote` and the MCP server's `get_advisors`, with the database checks Studio runs and checks from the Auth settings; the health checks answer "unavailable" | Yes, with health checks too, and the Management API |
| Data API exposure of new tables | New tables in `public` keep the default grants to `anon`, `authenticated` and `service_role` unless you revoke them (the change is a platform default); `pg_graphql` is off in new installs | New projects expose no new `public` table until you grant it, and `pg_graphql` is off; an upgrade revokes the default grants of existing projects once, and existing tables keep their grants | New projects follow it from 2026-05-30 (`pg_graphql` off from 2026-05-18); existing projects are scheduled for 2026-10-30 |
| Database Webhooks | Yes: the stack's database setup creates `pg_net` and the `supabase_functions` schema | Yes: **Enable webhooks** sets them up for a project; it refuses a `supabase_functions` schema that a project created itself | Yes |
| Point-in-time restore | Not included; you set up backups yourself | Yes, in the dashboard (in place, or as a new project) or with `supavise backups restore` on the server | Yes |
| Move a project from hosted Supabase | Supabase's restore guide covers the database only; Storage files, Edge Functions, settings and keys are yours to move | Yes: [a guide](#move-a-project-from-hosted-supabase) moves the database, users, Storage files, Edge Functions, settings and legacy keys, and [back](#move-a-project-off-supavise) | Between hosted projects, with Supabase's backup and restore guide |
| Edge Functions | Yes | Yes, on by default | Yes |
| Team roles and SSO | One shared dashboard login | Owner, Administrator, Developer and Read-only roles; SAML SSO | Yes |
| Usage reports and resource warnings: CPU, memory, connections, disk | Not available: Supabase's docs say reports are not available for self-hosted instances | Yes: Studio's Database report and resource warnings, measured on the server and kept for 92 days; the network, disk I/O budget, memory commitment, PgBouncer and Realtime charts stay at zero | Yes; detail depends on your plan |
| Read replicas | Not available | Yes, per project on a second Supavise server, added in Studio or with `supavise replicas` | Yes |
| API load balancer | Not available | Yes, once a project has a replica: reads go to the nearest healthy database | Yes |
| Failover | Not built in; you set it up yourself | A switchover or failover of one project or the whole server, by hand; automatic on AWS only, with a fence | Managed by Supabase; depends on your plan |
| Storage on S3 | You set it up yourself | Optional, with `supavise storage migrate --to s3`; a server failover needs it | Yes |
| High availability | Not built in; you set it up yourself | Two servers: a standby copy of every replicated project and of the registry, so the second server can take over. One server alone has none. | Managed by Supabase; depends on your plan |
| Where it runs | Your server | Your server or your AWS account | Supabase's cloud |
| Who you pay | Your hosting provider | Your hosting provider | Supabase |

Some hosted features depend on your Supabase plan. The self-hosted column follows [Supabase's self-hosting docs](https://supabase.com/docs/guides/self-hosting) and its Docker Compose setup. The docs also say that self-hosted Supabase is community-supported.

## Updates and maintenance

A Supavise release is a tested bundle: the `supavise` binary plus pinned versions of every Supabase service. Before a release ships, it passes the conformance suite and a test that upgrades a node with data from the previous release.

**The routine.** Run these on the server:

```bash
sudo supavise upgrade --check   # is there a newer release, and what changes?
sudo supavise upgrade --plan    # what will update and restart
sudo supavise upgrade           # apply it
sudo -u supavise supavise status
```

`supavise upgrade` checks that the node is healthy and the release is signed, then backs up every project before it changes anything. It also brings the host forward (unit files, directories, the firewall rule for the mesh port) with `supavise system converge`, which restarts no project. It restarts Supavise (HTTPS pauses for a few seconds), updates the shared services one at a time, then updates projects: one canary first, then batches of five, with a health check after each. A project that restarts drops its connections briefly. On a server that did not collect logs before, the connection pooler also restarts once, which drops pooled connections, in an automatic upgrade window too; the plan lists this under the host changes. The rollout stops at the first failure and puts the node back on the previous release.

**Two servers and AWS stacks.** Run `supavise upgrade` on each server, the leader first when the release adds registry migrations: a follower one release behind runs against the leader's newer registry. While the two run different releases, automatic failover waits. On AWS, `sudo -E supavise upgrade --aws` also brings the CloudFormation stack forward, with your AWS credentials. It shows a change set and refuses any change that would replace the instance, the data volume or the address. [Bring a v0.1.x AWS stack forward](../deploy/README.md#bring-a-v01x-aws-stack-forward) has the steps, and the FAQ below the order to follow.

**Going back.** `sudo supavise rollback` returns to the previous release; the node keeps the last three. If the newer release changed Supavise's own database, rollback refuses and explains how to restore that database from its pre-upgrade backup first. Going back to a release without log collection restarts the connection pooler and leaves the collected logs on disk ([details](#settings-disk-and-removal)).

**Automatic upgrades (opt-in).** By default the node only tells you a release exists. To let it upgrade itself inside a weekly window:

```bash
sudo supavise update config --mode auto --window "Sun 03:00-05:00"
sudo supavise update status    # settings, the next window, the last automatic run
```

An automatic upgrade runs only inside the window and only when the node is healthy and backed up. If one fails, automatic upgrades pause until you run `sudo supavise update resume`.

**Project upgrades.** As on hosted Supabase, a project's Owner or Administrator upgrades that project's services from **Project Settings**, **General**, **Service versions**, or with `sudo -u supavise supavise projects upgrade <ref>`. `sudo supavise upgrade --include-postgres` moves every project's Postgres release as part of a node upgrade.

**What a project upgrade checks.** The plan refuses an upgrade that would leave an extension without its code, and says why. For example, Postgres 17.12.0.006 ships `pg_graphql` 1.6.3 without a 1.6.2 script. When both releases' scripts are the same bytes, the upgrade only records the new extension version. When they differ, which is the case for the arm64 build of Postgres 17.11.0.004-r1, the plan refuses and names the choices: stay on the current release, or drop the extension (without `CASCADE`) and create it again. The upgrade also runs the reviewed migrations that the new Postgres release ships and the old one lacks.

**Rolling Realtime back.** A Realtime release older than v2.148.5 can't subscribe to Postgres Changes on a project whose database a newer Realtime already migrated. Broadcast and Presence keep working. The plan and `supavise rollback` say so, and print the SQL that restores the old index. The automatic rollback of a failed upgrade prints the same note and adds it to the final message and the notification. Restoring the pre-upgrade backup is the other way back.

**OS patches.** New installs apply security updates for Ubuntu or Debian automatically. When a patch needs a reboot, the node reboots inside the maintenance window, and projects start again on their own. Turn this off with `sudo supavise update config --os-security-updates=false` or `--os-reboot never`.

**Planned work.** `sudo -u supavise supavise maintenance announce --at "2026-10-12 22:00" --duration 2h --message "Database maintenance"` shows a notice in the dashboard and quiets alerts during the window.

## Sizing and cost

A node needs about 1.5 GB of memory for itself and about 150 MB per idle project. A project that serves traffic needs more, so size up for busy projects.

| Instance (AWS example) | Memory | Idle projects that fit |
|---|---|---|
| `t4g.medium` | 4 GiB | about 10 (a trial) |
| `t4g.large` (default) | 8 GiB | about 35, or about 20 with room for traffic |
| `t4g.xlarge` | 16 GiB | about 90 |
| `m7g.2xlarge` | 32 GiB | about 200 |

Logs add disk use, up to 10 GiB per server by default, and a collector process that systemd limits to 256 MB of memory and half a CPU. Neither is in the figures above, and the cost of log collection and log queries is not measured on a server.

These figures come from measurements up to 50 projects on amd64 and arm64 ([docs/reference/footprint.md](reference/footprint.md)); the 32 GiB row extends them.

Each project has a compute size, Nano to 16XL as on hosted Supabase, Micro by default. Change it in Studio under Compute and Disk or with `supavise projects resize <ref> --size small`; `supavise projects sizes` shows which sizes the node can give now ([project sizes and disk](../deploy/README.md#project-sizes-and-disk)). On AWS you pay AWS directly for the instance, storage and traffic; the deploy guide lists each item in [What it costs](../deploy/README.md#what-it-costs).

## FAQ

**Is Supavise an official Supabase product?**
No. Supavise is an independent open-source project and is not affiliated with or endorsed by Supabase Inc. It runs Supabase's open-source services.

**Does it replace hosted Supabase?**
Not entirely. You get organizations, projects, the dashboard, the CLI, branching and backups on a server you run. The differences:

- High availability needs a second server. On one server, if the server stops, its projects stop. With two, you move a project or the whole server by hand, and on AWS the servers can do it on their own. [Read replicas and failover](#read-replicas-and-failover) has the steps.
- Management API operations that Studio, the CLI and the MCP server don't call, such as billing and log drains, answer with empty placeholders.

**Do my apps need to change?**
No. Apps use the same client libraries and API paths as on supabase.com; only the host name changes, to `<ref>.api.<domain>`.

**Why do replicas need a second server?**
A replica on the project's own server would share the failures it should protect against (the disk, the host, the power) and would draw on the same memory and CPU, so Supavise does not offer one there: the setup answers "Read replicas on the same server as the primary are not offered." The second server also holds a standby copy of the registry, which lets it take over as leader. It can sit in another availability zone or region.

**What happens to Auth during a failover?**
A project's Auth (GoTrue) runs where the project's primary runs. A failover starts it again on the server that took over, behind the same project URL, with the same keys and JWT secret, so tokens that clients already hold stay valid. Its users and sessions live in the project's database, which the replica copied, so a failover loses the sign-ins and token refreshes that were inside the replication lag (the lag shows in Studio, and a failover refuses a replica more than 30 seconds behind unless you pass `--force`). A planned switchover loses nothing. While a move runs, the project shows RESTARTING and requests to it can fail; they work again at the same URL when the move ends.

**Do read replicas follow a change of the JWT secret?**
Yes, while their server answers. Changing the legacy JWT secret in the dashboard restarts the PostgREST of each running replica on its own server, after the project's own services; the replica's database keeps running. If a replica can't be updated, the dashboard shows a failure and names it. The change stays in force, because taking it back would restore the old secret. Until you restart that replica (**Database**, **Read Replicas**) or save the same secret again, it refuses the new keys and still accepts tokens signed with the old secret. `supavise projects rotate-keys` can't reach other servers: it prints the new keys and then names the replicas to restart. A change to the project's signing keys reaches the replicas the same way: PostgREST on the replica reloads its key file, and a replica that could not follow is named in the answer and keeps trusting the previous keys until you restart it.

**Can I use the file backend?**
It depends on which one:

- **Backups on local disk** (`[backup]` is a `file://` path). A second server cannot read them, so `supavise node token` refuses, and `[replicas] default = "all"` and the automatic failover modes are refused. Point `[backup]` at an S3-compatible bucket first.
- **Storage on files** (`[fleet] storage_backend = "file"`, the default). Replicas and the failover of one project work. A failover of the whole server refuses, because the files exist on the old server only. Move them with `sudo -u supavise supavise storage migrate --to s3`: it copies while Storage serves, then pauses Storage's writes for a short time (uploads get 503 with `Retry-After: 5`) while it switches, and reads fail while Storage restarts on the bucket. `--rollback` goes back.

**How do I upgrade an AWS stack made by v0.1.x?**
Follow the [deploy guide](../deploy/README.md#bring-a-v01x-aws-stack-forward) and keep this order. First rehearse on a throwaway stack: `deploy/aws/rehearse.sh` (in a checkout of the release's tag) makes one from the v0.1.1 template, updates it, checks that the instance was not replaced and deletes it; it costs money while it runs. Then on the node, run `sudo supavise upgrade`: the v0.1.x binary drives this first step and brings the binary and the host forward. After that, run `sudo -E supavise upgrade --aws` with your AWS credentials, or `supavise-aws-deploy.sh update --stack <name>` in CloudShell. Read the change set. It adds resources and permissions and changes tags; the script refuses anything that would replace the instance, the data volume or the address, and applies the rest only after you type `apply`. A stack made in the CloudFormation console (its `AmiId` is empty) shows the instance and what refers to it as guarded: CloudFormation decides only while the change set runs whether they are replaced, so the change set runs under a temporary stack policy that denies any replacement, and an update that would need one rolls back instead. Rehearse that case with `rehearse.sh --console-stack`. Nothing has run against a real stack in this repository's tests, so the rehearsal is the check.

**Is my data backed up?**
Yes: databases, Storage files and Edge Functions, unless Storage uses its S3 backend (`[fleet] storage_backend = "s3"`), whose files stay in your own bucket: turn on versioning there. Every database archives its WAL continuously and takes a nightly base backup, and you can restore to any point in the retention window (7 days by default). The nightly run also copies each project's Storage files and Edge Function deployments to the same place, keeping only what changed.

- Backups go to local disk unless you give an S3 bucket. A bucket keeps them off the server.
- A restore returns files to the last nightly copy before the time you choose, not to that second. Hosted Supabase's database backups do not include Storage files, so this goes further than hosted.
- The master key, `/etc/supavise/master.key`, unseals the passwords inside backups and is not in them. Run `sudo -u supavise supavise system export-key` and keep the output offline, or keep an encrypted copy in the bucket with `system escrow-key`. Without the key, a lost server cannot be rebuilt from its backups.
- On AWS, daily snapshots of the data volume add a whole-node fallback.
