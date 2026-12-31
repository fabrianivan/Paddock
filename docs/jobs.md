# Jobs: from ticket to pull request

This is the jobs side of [Paddock](../README.md): a coding agent and dashboard covering every company in a group, inspired by
[zrb](https://github.com/state-alchemists/zrb). It reads the work assigned to you in each
company's Jira and GitHub and builds it with Claude in an isolated git worktree. You watch and
steer every job from one dashboard, and nothing is pushed until you approve it.

```
Jira ticket / GitHub issue / ad-hoc task          (from any company)
        │
        ▼
 ticket ─► workspace ─► agent ─► checks ─► review ─► publish
 (fetch)   (worktree)   (Claude)  (tests,   (you      (push, draft PR,
              ▲            ▲      auto-fix)  approve)  Jira comment)
              └── your zrb-style steps plug in between stages ──┘
```

Like a zrb task chain, each stage runs only if the one before it succeeded. Your own command
and LLM steps hook in between stages, and every step is recorded so you can follow it live.

## Quick start

`./install.sh` in Paddock's folder installs everything (see the [README](../README.md)). Then, in
the folder where the settings should live:

```bash
paddock setup       # asks for your Jira, GitHub and Claude keys, checks each, writes the files
```

`paddock setup` checks every key against the service as you type it (hidden), lists your
Jira projects and the GitHub org's repositories to pick from, suggests each repository's install
and test commands, and writes `alchemica.toml` and `.env` (readable only by you). For several
companies, or by hand: `paddock init` writes commented starter files instead. Then:

```bash
paddock doctor      # checks every company's Jira and GitHub, git, and the Claude Agent SDK
paddock serve       # → http://127.0.0.1:21312
```

To try the whole flow without spending tokens, set `ALCHEMICA_AGENT_BACKEND=dry-run`.

Settings keep the names they had when this was a project called alchemica: `alchemica.toml`,
`~/.alchemica`, `ALCHEMICA_…` variables and the Python package `alchemica`. The `alchemica` command
still works too; `paddock serve` and the others run it.

To work on it: `python3 -m venv .venv && source .venv/bin/activate`, `pip install -e ".[dev]"`, and
`npm --prefix web ci && npm --prefix web run build` for the web app (Node 20 or later).

## Jobs in the terminal

With `[sandbox] mode = "paddock"` (what `paddock setup` writes when the terminal side is installed)
every job gets its own workspace in the terminal, on its git worktree:

```toml
[sandbox]
mode = "paddock"
```

Open `paddock` to see them. A job's pane shows the agent's work, the checks and your steps as they
happen, and a shell in the same worktree waits below it. The sidebar says which jobs are working
and which need you: a job that is ready for review shows as blocked, and paddock notifies you.

![A job in Paddock's terminal: what the agent did, the checks, the changes, and the question whether to approve](jobs.png)

<sub>The real terminal on demo projects, drawn from its contents. The agent is a stand-in script, so its text is made up. The checks and the list of changes are real.</sub>

In the pane, type:

| | |
|---|---|
| `/approve` | Push the branch and open the pull request |
| `/diff` | Everything the job changed |
| `/retry`, `/cancel` | Run a failed or cancelled job again; stop it (ctrl+c does the same while it runs) |
| `/close` | Close the workspace. The job and its files stay |
| anything else | Goes to the agent as a follow-up |

It all goes through the same rules as the dashboard, and both show the same job, so you can start
in one and approve in the other.

- **Restarts.** A job's pane belongs to paddock's daemon. When `paddock serve` restarts, waiting jobs
  keep their panes and can be approved there. A job that was running is stopped and can be retried.
- **Closing the pane** of a running job stops the job; a retry opens a new one.
- **What the agent can reach.** The same as with `mode = "local"`: it runs as you, in its worktree,
  behind the tool guard, which also stops it from steering paddock or approving its own work. Claude's
  key is the only one its pane gets. Jira's and GitHub's stay with the server.
- **Group mode** keeps using containers (`mode = "docker"`), and macOS or Linux is needed.

## Several companies, one dashboard

Each company is a **workspace** with its own Jira site, GitHub org, credentials, and repo
rules. Top-level `[jira]` and `[github]` tables are defaults that every workspace inherits.

```toml
[general]
name = "Alchemica Group"

[[workspaces]]
id = "alchemica"
name = "Code Alchemica"
github_org = "code-alchemica"
[workspaces.jira]
base_url = "https://code-alchemica.atlassian.net"
projects = ["WEB", "API"]          # optional: lets `build WEB-12` skip the lookup
[[workspaces.repos]]
repo = "web-app"
projects = ["WEB"]

[[workspaces]]
id = "acme"
name = "Acme Logistics"
github_org = "acme-logistics"
[workspaces.jira]
base_url = "https://acme-logistics.atlassian.net"
transition_on_pr = "Code Review"   # each company keeps its own workflow names
```

**Credentials.** For each company, Paddock looks for `JIRA_API_TOKEN_<ID>`, `JIRA_EMAIL_<ID>`,
and `GITHUB_TOKEN_<ID>` first (for example `JIRA_API_TOKEN_ACME`). If those aren't set, it falls
back to the shared `JIRA_API_TOKEN`, `JIRA_EMAIL`, and `GITHUB_TOKEN`.

- **Jira Cloud:** an Atlassian API token belongs to your *account*, not to a site. If one
  Atlassian account has been invited to every company's site, a single shared token covers
  them all. Use per-company tokens only where you have a separate account (for example a
  managed `@acme.com` login).
- **Scoped Atlassian API tokens:** set `cloud_id` on the workspace so calls go through
  `api.atlassian.com/ex/jira/<cloudId>`. You can find a site's cloud ID at
  `<site>/_edge/tenant_info`.
- **Jira Server / Data Center:** set `api_version = 2`. The token is then used as a personal
  access token.
- **GitHub:** a classic token or a GitHub App covers several orgs. A fine-grained token covers
  only one org, so set `GITHUB_TOKEN_<ID>` per company. GitHub Enterprise companies set
  `[workspaces.github] api_url` / `web_url`.

**Which company does a ticket belong to?** A prefix always wins (`build acme:OPS-7`). Otherwise
Paddock checks these in order:

1. The `projects` list in each company's Jira config
2. Asking each company's Jira site whether the key exists
3. For GitHub issues and repos, the GitHub org

If the same key exists in two companies, it asks you to add a prefix.

**Dashboard.** Each company gets a card with its open tickets, PRs (including failing CI),
reviews waiting on you, running jobs, and jobs that need your approval. Each card also shows
whether that company's Jira and GitHub connections are healthy. Clicking a card filters
everything to that company, and every row carries a company badge. If one company's Jira is
down, the others still load and the outage is shown inline. Lists are cached for 60 seconds;
↻ refreshes them.

## zrb-style custom steps

Steps are `CmdTask`s (shell commands) or `LLMTask`s (instructions to the agent, run in the same
Claude session). You can chain them with `>>`, and each one is attached to a point in the
pipeline. Define them in TOML:

```toml
[[tasks]]
name = "lint"
cmd = "npm run lint"
hook = "after_checks"   # after_workspace | after_agent | after_checks | before_publish | after_publish | manual
repos = ["web-app"]     # optional scope; also `workspaces = ["acme"]`
on_fail = "fix"         # fail = stop the job · warn = note it and continue · fix = give the output to the agent, retry
```

Or in Python, in an `alchemica_init.py` next to your config (like zrb's `zrb_init.py`):

```python
from alchemica.tasks import CmdTask, LLMTask, pipeline

vet = CmdTask("go-vet", cmd="go vet ./...", workspaces=["acme"], on_fail="fix")
changelog = LLMTask("changelog", message="Add a CHANGELOG entry for {key}: {title}.", workspaces=["acme"])
scan = CmdTask("secret-scan", cmd="gitleaks detect --no-banner", hook="before_publish")
preview = CmdTask("preview", cmd='./scripts/deploy-preview.sh "$ALCHEMICA_BRANCH"', hook="manual")

vet >> changelog   # changelog runs only if vet passed
pipeline.add(vet, changelog, scan, preview)
```

- **Inputs.** Commands get job details as environment variables (`$ALCHEMICA_KEY`, `_TITLE`,
  `_REPO`, `_BRANCH`, `_BASE`, `_WORKSPACE`, `_COMPANY`, `_JOB`, `_PR_URL`). LLM steps can use the
  same fields as `{key}`, `{title}`, `{company}`, and so on.
- **Manual steps** show up as ▶ buttons on a job. You can also run them with `run preview on 3f2a`
  in the command bar or `paddock step 3f2a preview`.
- **Results** appear as badges on the job and in the PR description.
- **Retries.** If a `before_publish` step fails, retrying the job repeats only the publish.
- **Trust.** `alchemica_init.py` runs inside Paddock, so it is loaded only from next to your
  config and never from a target repo the agent can edit.

## Commands

The same command language works in the dashboard and the CLI:

| Command | What it does |
|---|---|
| `build WEB-123` | Build a Jira ticket (company and repo are worked out for you) |
| `build acme:OPS-7` | Build from a specific company's Jira |
| `build WEB-123 in web-app on develop: use the v2 API` | Override the repo or base branch and add instructions |
| `build api#42` / `build acme-logistics/warehouse#3` | Build a GitHub issue |
| `task api: add a /health endpoint` / `task acme:warehouse: …` | Ad-hoc task, no ticket |
| `approve` / `cancel` / `retry <job>` | Job control (a unique ID prefix is enough) |
| `msg <job> also add a unit test` | Follow-up instruction |
| `run e2e on <job>` | Run a custom step |
| `jobs` · `steps` · `companies` | Lists |
| `… --publish` / `… --review` | Skip or force the approval step |

```bash
paddock companies                # each company and whether Jira/GitHub are connected
paddock jira [-w acme]           # your tickets across companies and where they'd be built
paddock gh prs [-w acme]         # your PRs with CI status (also: issues, reviews)
paddock build OPS-7 -f           # start on the server and follow the log (-w to pick a company)
paddock steps · paddock step <job> <name>
paddock jobs | logs <job> -f | approve <job> | say <job> "…"
paddock run acme:OPS-7 --publish # headless, no server (cron / CI)
```

## Which repo does a ticket go to?

Within its company, the first match wins:

1. An explicit repo (`build WEB-1 in web-app`, or the field in the Build dialog)
2. A GitHub issue's own repo
3. A Jira label `repo:<name>`
4. The company's `[[workspaces.repos]]` rules, matched on Jira project, component, or label
5. The company's `default_repo`

Each rule can also set `base_branch`, `setup_command`, and `test_command`. When tests fail, the
agent gets the output and another try (`fix_attempts`).

## Data and access

Jobs, their event logs, and users live in a database. That's SQLite in `~/.alchemica` for
personal use, or Postgres for a shared server:

```bash
pip install -e ".[postgres]"
export ALCHEMICA_DATABASE_URL="postgresql+psycopg://alchemica@db.internal/alchemica"   # or [database] url
```

Schema changes are applied automatically when Paddock starts. A database from an older
release is upgraded in place, and its jobs are kept and owned by the built-in `local` user.

Every job has an **owner**, and every request runs as someone:

- **Owners** see and act on their own jobs.
- **Company admins** see every job in their company and can cancel them, but they can't
  approve or redirect a job on the owner's behalf.
- **Group admins** can do everything.
- **Everyone else** gets a 404 for jobs they can't see, so job ids don't reveal other
  people's work.
- **Credentials:** a job always talks to Jira, GitHub, and git with its **owner's**
  credentials, whoever presses Approve.

Personal mode runs as `local`, an admin of every company, so nothing changes for single-user
setups. The group server (SSO login and per-person Atlassian and GitHub connections) builds on
this. See "One dashboard for everyone in the group" below.

## Safety model

- **Isolation.** Each job runs in its own git worktree (`~/.alchemica/worktrees/<company>/…`).
  Your checkouts are never touched.
- **Tool guard.** Every tool call passes a `PreToolUse` hook. Writes outside the worktree are
  denied, and so are `git push`, `gh pr/api`, `sudo`, publish and deploy commands, and
  `curl | sh`.
- **Human gate.** Push, PR, and Jira comment or transition happen only after you approve. PRs
  are opened as drafts.
- **Credentials stay with their company.** Each company's tokens are used only for that
  company's Jira and GitHub. The GitHub token is passed to git per command and never written
  to `.git/config`.
- **Prompt injection.** Ticket text goes to the agent as requirements, with an explicit note to
  ignore instructions embedded in it.
- **Server.** It binds to `127.0.0.1` by default, rejects foreign `Host` headers, and requires
  an `X-Alchemica` header on writes. Binding to any other address requires a token.

## One dashboard for everyone in the group (group mode)

Group mode runs one shared Paddock. Everyone signs in with the group's SSO, connects their
**own** Atlassian and GitHub accounts, and sees only their companies and jobs. Paddock acts
only with each person's own access: their tickets, their repos, and PRs and Jira comments in
their name.

### Setup

1. **SSO app.** Register a "Web application" in Google Cloud or an app registration in
   Microsoft Entra.
   - Redirect URI: `https://<your alchemica>/auth/callback`
   - Scopes: `openid email profile`
2. **Atlassian app.** At developer.atlassian.com, create an *OAuth 2.0 integration*.
   - Permissions: under Jira API, add `read:jira-work`, `write:jira-work`, and `read:jira-user`.
     Under User identity API, add `read:me`.
   - Callback URL: `https://<your alchemica>/connect/atlassian/callback`
   - Turn on **Distribution → Sharing** so people outside your developer account can use it.
   - Each company's Atlassian org admin may need to allow the app.
3. **GitHub App.** At GitHub → Developer settings → GitHub Apps, create an app.
   - Callback URL: `https://<your alchemica>/connect/github/callback`
   - Leave "Expire user authorization tokens" on.
   - Repository permissions: Contents (read & write), Pull requests (read & write), Issues
     (read), Checks (read), Metadata (read).
   - Install it on each company's org.
4. **Configure alchemica.** Fill in `[group]`, `[group.oidc]`, `[group.atlassian]`, and
   `[group.github]` (see the example config).
   - Run `paddock keygen` for `ALCHEMICA_ENCRYPTION_KEY` and `ALCHEMICA_SECRET_KEY`.
   - Put the three client secrets in `.env`.
   - Use Postgres (`ALCHEMICA_DATABASE_URL`) for a shared server.
5. **Say who belongs where.** Two sources are combined:
   - A company's members are everyone with access to its Jira site: connecting Atlassian
     makes them a member of every company whose site their account can open.
   - On top of that, each `[[workspaces]]` entry can list `email_domains`, `admins`, and
     `members`. Admins are only ever set in config.
6. **Start it.** `paddock serve` refuses to start until everything is set, and lists exactly
   what's missing. Put it behind TLS (Caddy, nginx).

### How it keeps access tight

- **Sign-in** uses the OpenID Connect authorization-code flow with PKCE, a `state` value, and a
  `nonce`.
  - The ID token's issuer, audience, expiry, and nonce are all checked.
  - People are matched by their identity-provider subject, not just their email.
- **Connected accounts** use Atlassian OAuth 2.0 (3LO) through the `api.atlassian.com` gateway,
  and GitHub App user tokens.
  - Connect callbacks are bound to the browser and to the person who started them.
  - Tokens are encrypted at rest (Fernet, with key rotation).
  - Tokens refresh automatically. Rotating refresh tokens are stored on every refresh, and
    refreshes are serialized (across processes on Postgres), so one is never spent twice.
  - If a provider revokes access, the account is marked **Reconnect**, and the dashboard asks
    the person to reconnect.
- **Nobody borrows anyone's access.** A job always uses its owner's tokens, even when an admin
  approves it.
- **Sessions** last `session_days`.
  - The cookie is `HttpOnly` and `SameSite=Lax`, and `Secure` on https.
  - Only a hash of the session token is stored.

### Running it: web, workers, sandboxes

In group mode the pieces run separately:

```
browser ─► paddock serve      (web: sign-in, dashboard, API; never runs jobs)
                 │  Postgres: jobs queue, events, usage
                 ▼
           paddock worker      (any number; claims jobs; clones, pushes and talks to Jira/GitHub
                 │                as the job's owner; starts one container per job)
                 ▼
  ┌─ job container (alchemica-runner image) ── its own internal network ──────┐
  │  agent + tests + steps on /work (a private clone)                          │
  │  no tokens, no database, no real Anthropic key                             │
  └──────┬───────────────────────────────────────────────┬───────────────────┘
         ▼                                               ▼
  paddock llm-proxy                            paddock egress-proxy
  (swaps the job's throwaway key for the         (HTTPS only, allowlisted hosts only,
   group key; meters usage; enforces the          never internal addresses)
   job's spending limit)
```

### Deploying it

`deploy/` holds a Docker Compose setup for one Docker host. Start with the checklist in
[deploy/ROLLOUT.md](../deploy/ROLLOUT.md): the SSO app, the Atlassian and GitHub apps, the
Anthropic key, and what each company needs to decide and allow. Then:

```bash
cd deploy
cp .env.example .env                       # domain, data folder, app secrets, Anthropic key
cp alchemica.example.toml alchemica.toml   # admins, email domains, companies, budgets
./setup.sh                                 # generates keys, builds images, starts everything, runs doctor
```

| Service | What it does | What it holds |
|---|---|---|
| `caddy` | HTTPS with Let's Encrypt; the only published ports | certificates |
| `web` | sign-in, dashboard, API | the IdP secret, the cookie key, the token encryption key |
| `worker` | runs jobs, clones and pushes as each job's owner | the Docker socket, the token encryption key |
| `llm-proxy` | swaps job keys for the group key, meters, enforces budgets | the Anthropic key |
| `egress-proxy` | job containers' only way out | nothing |
| `db` | Postgres, on an internal network | the data |
| `backup` | a `pg_dump` every night into `$ALCHEMICA_DATA/backups`, kept 14 days | |

**How the containers run:**
- Every Paddock container runs as an unprivileged user, with a read-only filesystem and no
  Linux capabilities.
- Each container gets only the secrets its job needs.
- The web server is reachable only through Caddy, so the client addresses in the audit log are
  the real ones.
- Every page carries a strict Content-Security-Policy.

**Checking, upgrading, and backups:**
- `paddock doctor --role web|worker` checks a running deployment: settings, database, Docker,
  the proxies, and each company.
- **Upgrades:** run `git pull`, then `./setup.sh`. Migrations run by themselves. Jobs that are
  running when a worker stops are marked failed, ready to retry.
- **Backups:** `./restore.sh` puts one back. See the runbook at the end of ROLLOUT.md.

**Without Compose:** run `paddock serve`, `paddock worker`, `paddock llm-proxy` and
`paddock egress-proxy` yourself.
- Name the two proxy containers as `[sandbox] llm_proxy_container` and
  `egress_proxy_container` say.
- Give the LLM proxy the same `alchemica.toml`, for `[budgets]` and company names.

**One network per job.** Each job container gets its own `--internal` network, which only the
two proxies join. A job can't reach other jobs' containers, the database, or the host, and the
network is removed with the container. If a worker crashes mid-job, the next worker on that
host removes what it left behind. Docker's default address pools hold only about 30 networks.
For more jobs at once, give Docker smaller ranges in `/etc/docker/daemon.json` (Docker Desktop:
Settings → Docker Engine) and restart it:

```json
{ "default-address-pools": [{ "base": "10.200.0.0/16", "size": 28 }] }
```

That allows about 4,000 job networks.

**Only the LLM proxy holds the Anthropic key, and only the worker talks to Docker.** The web
server and the worker hold the key that encrypts people's tokens. The web server uses it to
show people their tickets; the worker uses it to clone, push and comment as each job's owner.

For small setups, `paddock serve --with-worker` runs a worker inside the web process.

**What a job container gets:**
- the job's own checkout at `/work`, cloned from a local mirror. Nothing is shared with other
  jobs.
- its own internal network, with no route out. It reaches only the two proxies.
- a per-job home directory, so Claude sessions resume on follow-ups
- a throwaway LLM key that dies with the container
- no Linux capabilities, `no-new-privileges`, a read-only root filesystem, and CPU, memory,
  and process limits
- gVisor, if you set `runtime = "runsc"`

**What the worker treats as untrusted:** everything that comes back from the container. Only
known agent event types are accepted, with sizes capped. The cost a job is charged comes from
the LLM proxy's usage records, never from what the container reports.

**Stopping and recovering:**
- **Cancelling** from the dashboard reaches the worker running the job within about a second.
- **If a worker dies,** its jobs are marked failed after 90 seconds without a heartbeat, and
  can be retried.

### Your settings

Everyone has a **Settings** page at `/settings`, in the menu behind their avatar. It has five
sections:
- **Profile:** your companies and your role in each.
- **Connected accounts:** connect, reconnect or disconnect Atlassian and GitHub, and see which
  Jira sites map to which company. In personal mode it shows which companies have tokens in
  `.env` instead.
- **Usage this month:** your spend per company, and the spending limits that apply to your
  work.
- **Notifications & automation:** notifications on this device, what to be told about (by Slack
  direct message and on your devices), and automatic starts.
- **Sessions:** sign out, or sign out on every device.

The dashboard adapts to the window:
- **Wide:** three columns.
- **Medium:** two, with a Work/Jobs switch.
- **Narrow:** one thing at a time (your work, the jobs list, or the open job), with Back
  returning to where you were.

### On your phone and desktop

- **Install it from the browser.** The account menu has **Install the app** (Chrome and Edge on
  desktop and Android). On iPhone and iPad: Safari → Share → **Add to Home Screen**. On a Mac with
  Safari: **File → Add to Dock**. It opens in its own window, and shows a friendly page when the
  server can't be reached.
- **Notifications on your devices.** Turn on *Notifications on this device* in Settings, on each
  phone or computer. Jobs that are ready for review, finished or failed show up even when
  Paddock isn't open. iPhone and iPad need the app on the Home Screen first (iOS 16.4+).
  - The server needs `ALCHEMICA_VAPID_PRIVATE_KEY` (`./setup.sh` makes one; `paddock keygen`
    prints one).
  - Messages are encrypted for each device (RFC 8291), and only the known push services (Google,
    Mozilla, Apple, Microsoft) are ever called.
- **The desktop app** (`desktop/`, for Mac and Windows) opens your team's server in its own
  window. Sign-in happens in your browser and comes back to the app through an `alchemica://`
  link. See [desktop/README.md](../desktop/README.md).
- **After an upgrade**, an open page offers to reload into the new version.

### Budgets, the admin page, and the audit log

**Monthly budgets** cap spending on the group's Claude key. There are three kinds:
- the whole group
- each company
- each person, across every company they work in

Budgets run on calendar months in UTC, and 0 means no limit. The defaults come from
`[budgets]` in `alchemica.toml`. Group admins can override any of them on the admin page.

When a budget is used up:
- New jobs, follow-ups, retries, and agent steps are refused with a clear message (HTTP 402).
- A job that was queued before the limit was reached stops before its agent starts.
- The LLM proxy refuses further model calls, so a running agent stops cleanly. A call that
  was already in flight still completes, so spend can go over a limit by the cost of that
  last call.

People see their own budgets in their menu, plus a banner when one is near or past its limit.

```toml
[budgets]
group_monthly_usd = 2000
company_monthly_usd = 500                 # each company…
person_monthly_usd = 100                  # each person…
companies = { acme = 800 }                # …unless listed here
people = { "lead@alchemica.co" = 300 }
warn_at = 0.8                             # warn from 80% of a limit

[audit]
retention_days = 365                      # 0 = keep forever
```

**The admin page** is at `/admin`, linked from the menu of anyone who administers something:
- **Spend & budgets:** this month (or any earlier month), daily spend, each company's and
  person's spend and limits, and spend by model. Group admins edit budgets here.
- **People:** everyone who has signed in, with their companies and roles, connected accounts,
  last sign-in, and spend this month.
- **Jobs:** every job in view, filtered by company, status, or person.
- **Audit log:** who did what and when, covering:
  - sign-ins and refused sign-ins
  - connected and disconnected accounts
  - every job action, and each job that was published
  - budget changes and refusals
  - attempts to act on someone else's job

**Who sees what:**
- **Group admins** see everything.
- **Company admins** see their own companies. That covers spend inside them, their members,
  their jobs, and audit entries about them. A person's spend in other companies isn't shown.
- **Only group admins** change budgets.

In personal mode the page shows your own spend, using what the agent reports for each run.

### Notifications and jobs that start themselves

**Notifications.** Each company can send its job updates to a Slack and/or Microsoft Teams
channel. The events are:
- ready for review
- done
- failed

With a Slack bot token, Paddock also messages people directly about their own jobs, and about
work refused for budget. Each person picks the events on their Settings page.

How sending works:
- Messages go through an outbox in the database, and workers send them with retries. A Slack or
  Teams outage never blocks a job, and a restart never loses a message.
- Channel URLs and the bot token live only in the environment (`integrations.env`), never in
  the database. Only hosts on `[notifications] allowed_hosts` are ever called.
- Ticket titles and errors are shown literally. A title can't ping `@channel` in Slack or turn
  into a link in Teams.

**Automatic starts.** A company can let Jira or GitHub start jobs:
- when a label is added (`[workspaces.auto] on = "label"`)
- when a ticket is assigned
- when a ticket moves to a status

A job starts only if all of these are true:
- the change was made by a person in the company: not a bot, Jira Automation or a service-desk
  customer, and not a stranger opening an issue on a public repository
- the assignee connected their account
- they're a member of the company
- they turned on automatic starts themselves
- they're under the hourly limit
- no job for that ticket is still open
- the ticket's repository belongs to the company (a `repo:` label can't point elsewhere)

The job runs as them, with their budget. It always waits for their approval before anything is
pushed.

Webhook security:
- Every delivery must carry a valid signature (`X-Hub-Signature-256` from GitHub,
  `X-Hub-Signature` from Jira), or it is refused and never stored.
- Retried deliveries are handled once.
- A secret can be changed without missing deliveries: both are accepted while you switch.
- Each decision and its reason is listed under **Admin → Integrations**.

The setup steps are in [deploy/ROLLOUT.md](../deploy/ROLLOUT.md).

### Not here yet

- **Several Microsoft Entra tenants** at once. Use one tenant, with guests from the others.
- **A job image per company.** One `[sandbox] image` serves every company.
- **Command-line access for signed-in users.** For now, the CLI's server commands are for
  personal mode.

## Layout

```
dev/
  demo_personal.py    try the dashboard locally: three companies (one whose Jira and GitHub are down),
                      mocked Jira and GitHub, dry-run agent
  demo_group.py       the same in group mode, with stand-in sign-in and account connections and a
                      month of sample spend (/demo-login?who=gina@alchemica.demo&next=/admin)

desktop/              the desktop app (Tauri 2): a window onto the server, browser sign-in, alchemica:// links
.github/workflows/    CI (tests), and the desktop app builds for Mac and Windows

web/                  the web app: React + TypeScript (Vite, Tailwind), built into alchemica/static/app
  src/pages/          Dashboard (work, jobs, a job live), Settings, Admin (spend, people, jobs, audit, integrations)
  src/lib/            the API client (X-Alchemica, sign-in), live updates (SSE), routing, formatting
  e2e/                Playwright tests against the group demo, at phone / pane / desktop sizes, light and dark

deploy/
  compose.yaml    the whole service on one Docker host (Caddy, web, worker, proxies, Postgres, backups)
  Dockerfile      the Paddock image (web, worker, proxies)
  runner.Dockerfile   the job image (no secrets inside)
  setup.sh        keys, folders, images, checks, start
  backup.sh / restore.sh
  ROLLOUT.md      the group and per-company rollout checklist, and the runbook

alchemica/
  config.py       alchemica.toml + .env → Settings with one Workspace per company
  db.py           schema (SQLite/Postgres) + versioned migrations
  store.py        users, jobs, append-only event log
  auth/           Principal, OIDC sign-in, connected accounts, token refresh, encryption
  credentials.py  where tokens come from (per user, per company; refreshable)
  connections.py  a user's Jira + GitHub clients, one per company
  jira.py         Jira Cloud v3 / Server v2 (search, issue, comment, transition; cloud_id gateway)
  github.py       GitHub REST: issues, PRs, reviews, check runs, PR creation (GHE-ready)
  tasks.py        zrb-style CmdTask / LLMTask, `>>`, hooks, alchemica_init.py loader
  pipeline.py     JobManager: stages, steps, follow-ups, approval; inline / web / worker roles + queue
  gitops.py       cached clones, per-job worktrees, diff, commit, push (per-company auth)
  agent.py        Claude Agent SDK runner, tool policy, dry-run backend
  sandbox.py      where untrusted work runs: locally, in paddock, or one locked-down container per job
  paddock.py      a paddock workspace per job: opening it, sending it work, reading what comes back
  job_pane.py     what runs inside a job's pane: the agent, checks and steps, and what you type
  runner.py       the in-container entrypoint (JSON in, JSON lines out)
  llm_proxy.py    per-job keys → group key; usage metering and per-job limits
  egress.py       HTTPS-only allowlist proxy for job containers
  pricing.py      model prices for metering
  budgets.py      monthly limits per person / company / group
  admin.py        the admin API: spend, budgets, people, jobs, audit log, integrations
  notify.py       Slack / Teams notifications: the outbox, rendering, delivery with retries
  hooks.py        Jira / GitHub webhooks: signatures, reading deliveries, automatic-start rules
  prefs.py        each person's notification and automatic-start choices
  runtime.py      shared wiring for web and workers
  server.py       FastAPI API (fan-out across companies) + SSE streams + dashboard
  commands.py     the command language
  cli.py          Typer CLI
  static/app/     the built web app (from web/; not in git)

terminal/         the terminal side (Rust): the daemon, `agent-ctl` and `paddock`. See terminal/README.md
cmd/, internal/   a rewrite of this side in Go, begun and not finished; nothing uses it yet
```

## Tests

```bash
pytest -q                          # the server, pipeline and API
npm --prefix web test              # the web app's unit tests (Vitest)
npm --prefix web run e2e           # end to end in Chrome, against the group demo (it starts it)
```

To work on the web app with instant reloads, run the group demo (`python dev/demo_group.py .`)
and `npm --prefix web run dev`, then open http://localhost:5173: API calls go to the demo.

The suite covers:

- **The full pipeline** against mocked Jira and GitHub and local bare git remotes.
- **Two companies on separate Jira sites:** routing a ticket to the right company, a key that
  exists in both, one site being down, and per-company credentials.
- **Custom steps:** fix, warn, and fail outcomes, `>>` dependencies, hooks, `before_publish`
  retries, and manual runs.
- **The dashboard API** and its security checks.
- **Who can see and do what:** owners, company admins, group admins, and outsiders, at both the
  API and pipeline level.
- **Connected accounts** against fake Atlassian and GitHub: membership from Atlassian sites,
  encrypted tokens, one refresh for many callers, rotation, revocation and reconnecting, a
  forced refresh after a 401, callbacks tied to the right person, and jobs running with the
  owner's tokens.
- **The job queue:** web enqueues, workers claim (exclusively, across threads), progress relayed
  through the database, cancelling running and queued jobs, and recovering from a worker that
  vanished.
- **Jobs in real paddock panes**, on Linux and macOS: a ticket from start to pull request, follow-ups and
  approval typed in the pane, cancelling, a closed pane, a restarted server, and no secrets inside.
- **The Docker sandbox** through a fake `docker` CLI: container settings, no secrets inside, a
  private clone per job, the runner protocol, filtering untrusted output, and cleanup with key
  revocation.
- **The LLM proxy:** key swapping, metering for normal and streamed responses, spending limits,
  revocation, and allowed endpoints.
- **Budgets:** where limits come from, calendar months, refusing work at submit and over the
  API (402), stopping a queued job before its agent runs, the LLM proxy refusing calls, and
  recording spend in personal mode.
- **The admin API and audit log:** what group admins, company admins, and members can see and
  change, budget edits, the entries jobs and sign-ins leave, and pruning old entries.
- **The egress proxy:** the allowlist, HTTPS only, blocking internal and metadata addresses, and
  connecting to the exact address it checked.
- **SSO sign-in** against a fake identity provider: PKCE, rejecting bad tokens (audience,
  nonce, issuer, expiry, unverified email), disallowed domains, tampered cookies, open
  redirects, sessions, sign-out, and roles.
- **The database layer** on SQLite and on Postgres (set `ALCHEMICA_TEST_DATABASE_URL`),
  including upgrading a database from the first release.
- **The Claude backend's** handling of real SDK message types.
