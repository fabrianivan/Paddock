# Rolling out alchemica to the group

Three parts: setting up the server once, bringing each company on board, and running it day
to day. Tick the boxes as you go.

## 1. Once, for the whole group

### The server
**Quick path on a fresh Ubuntu 24.04 VM.** The steps:
1. **Prepare the VM.** It installs Docker, sets the network pools and the firewall, and turns on
   security updates and swap:
   `scp deploy/bootstrap-vm.sh you@server: && ssh you@server sudo bash bootstrap-vm.sh`
2. **Fill in the settings on your computer.** Copy `deploy/.env.example` to `deploy/.env` and
   `deploy/alchemica.example.toml` to `deploy/alchemica.toml`, then fill them in (see below).
3. **Send the code and the settings:** `deploy/ship.sh you@server`. It never overwrites the
   server's own `deploy/.env`.
4. **Start it on the server:** `ssh you@server 'cd /opt/alchemica/deploy && ./setup.sh'`

The checklist below says what each part needs.

- [ ] A Linux machine with Docker Engine and Compose v2 (`docker compose version`).
- [ ] **Size:** each running job may use up to 2 CPUs and 4 GB of memory (`[sandbox]` cpus and
      memory). Plan for `max_concurrent_jobs` × that, plus about 2 GB for alchemica itself.
      Leave 50 GB or more of disk for repository mirrors and job checkouts.
- [ ] **DNS:** an A/AAAA record for the dashboard (e.g. `alchemica.your-group.com`) pointing at
      the server.
- [ ] **Firewall:** ports 443 (HTTPS) and 80 (certificate renewal) open, nothing else inbound.
- [ ] **Docker networks:** each job gets its own network, and Docker's defaults allow only about
      30. Put this in `/etc/docker/daemon.json`, then restart Docker:
      `{ "default-address-pools": [{ "base": "10.200.0.0/16", "size": 28 }] }`
- [ ] **Optional:** gVisor (`runsc`) for stronger job isolation, then `[sandbox] runtime = "runsc"`.

### Sign-in: the group's identity provider
Register `https://<domain>/auth/callback` as the redirect URI.
- [ ] **Google Workspace:** an OAuth client ID of type "Web application" in Google Cloud. If
      every company is in the same Workspace, make the consent screen *Internal*. Otherwise
      make it *External*; `[group] allowed_domains` still decides who gets in.
- [ ] **Microsoft Entra:** an app registration with a Web redirect URI and a client secret. Use
      the issuer `https://login.microsoftonline.com/<tenant-id>/v2.0`. One tenant is supported;
      people from other tenants can join it as guests.
- [ ] Put the client ID and secret in `deploy/.env`, and the issuer in `deploy/alchemica.toml`.

### Connecting people's accounts
- [ ] **Atlassian:** at developer.atlassian.com, create an OAuth 2.0 (3LO) integration.
  - Callback URL: `https://<domain>/connect/atlassian/callback`
  - Jira scopes: `read:jira-work`, `write:jira-work`, `read:jira-user`
  - User identity scope: `read:me`
  - Turn on **sharing** in the app's distribution settings, so people outside your own site
    can use it.
- [ ] **GitHub:** create a GitHub App, owned by the group's main org, that any account can install.
  - Callback URL: `https://<domain>/connect/github/callback`
  - Expiring user tokens: on
  - Repository permissions: Contents and Pull requests (read & write); Issues, Checks and
    Metadata (read)
  - Put its URL name in `[group.github] slug`.
- [ ] Put both apps' client IDs and secrets in `deploy/.env`.

### Claude
- [ ] Create the group's API key in the Anthropic Console, in a workspace used only by
      alchemica. Set a spend limit there too, as a backstop behind alchemica's own budgets.
- [ ] Put the key in `deploy/.env` as `ANTHROPIC_API_KEY`. Only the `llm-proxy` container
      ever receives it.

### Install
```bash
cd deploy
cp .env.example .env                       # domain, data folder, the secrets above
cp alchemica.example.toml alchemica.toml   # admins, email domains, companies, budgets
./setup.sh
```
- [ ] `setup.sh` ends with `alchemica doctor`, and every line shows ✓.
- [ ] **Back up `deploy/.env` now**, to a password manager or secret store, apart from the
      database backups. It holds `ALCHEMICA_ENCRYPTION_KEY`; without it, every stored account
      connection is unreadable and everyone has to reconnect.
- [ ] Sign in as a group admin, connect your Atlassian and GitHub accounts, and open `/admin`.

## 2. For each company

### Decide
- [ ] Someone with the authority to do so approves sending this company's code and ticket text
      to Anthropic through the group's key. They also decide which repositories are in scope.
      Read Anthropic's commercial terms and data-retention options together with your legal or
      security team. Some clients' contracts may rule out some repositories.
- [ ] Name the company's admins: the people who see and can cancel every job in it.
- [ ] Set its monthly budget, in `[budgets] companies` or later on `/admin`.

### Configure (in `deploy/alchemica.toml`)
- [ ] Add a `[[workspaces]]` entry for the company:
  - `id`, `name`, `github_org`
  - `email_domains`, `admins`
  - `[workspaces.jira] base_url` and `projects`
- [ ] Add a `[[workspaces.repos]]` rule for each repository in scope, with its `setup_command`
      and `test_command`.
- [ ] **Toolchains:** if its repositories need more than Python and Node (Go, Java, Rust…),
      build a job image `FROM alchemica-runner:latest` that adds them, and set
      `[sandbox] image` to it. One image serves every company, so add each company's
      toolchains to the same image.
- [ ] **Private package registries:** add them to `[sandbox] extra_egress_allow`.
- [ ] Apply the changes: `docker compose up -d --force-recreate web worker llm-proxy egress-proxy`

### Let alchemica in
- [ ] **Atlassian:** if the company's Atlassian organization restricts third-party apps, an org
      admin allows alchemica's app.
- [ ] **GitHub:** an owner of the company's GitHub org installs the GitHub App and chooses the
      repositories in scope.
- [ ] If the org enforces SAML single sign-on, people may need an active SSO session before
      GitHub accepts alchemica's requests made for them.

### Pilot, then open it up
- [ ] One or two people sign in and connect both accounts. The dashboard shows their tickets
      under the company.
- [ ] Build one small ticket, review the diff, approve, and check the PR and the Jira comment.
- [ ] On `/admin`, check that the spend shows under the company and that the audit log has the
      job's entries.
- [ ] Tell everyone how it works:
  - nothing is pushed before they approve
  - jobs run with their own Jira and GitHub access
  - budgets apply, and they can see theirs in their menu

## 3. Notifications and automatic starts (optional, per company)

Values go in `deploy/integrations.env` (see `integrations.env.example`), and the rules go in
`deploy/alchemica.toml`. After a change, run
`docker compose up -d --force-recreate web worker`. To check, open **Admin → Integrations**: it
shows what's set up, sends test messages, and lists every webhook delivery and why it did or
didn't start a job.

### Slack
- [ ] **A company channel:** create (or reuse) a Slack app with *Incoming Webhooks*, add a webhook
      for the channel, and put its URL in `SLACK_WEBHOOK_URL_<ID>`. The URL is a secret. For a
      private channel, whoever adds the webhook must be a member of it.
- [ ] **Direct messages to people about their own jobs:** give the app's bot the scopes
      `chat:write`, `users:read` and `users:read.email`, and install it. A bot token works in one
      Slack workspace only:
  - companies that share the group's Slack use `SLACK_BOT_TOKEN`;
  - a company with its own Slack installs the app there too, and puts that token (`xoxb-…`) in
    `SLACK_BOT_TOKEN_<ID>`.
  - In the app's **App Home** settings, turn on the **Messages tab**: the messages appear there.
  - People are found by the email they sign in with.
  - Each person chooses which events reach them on their Settings page.

### Microsoft Teams
Office 365 connectors (the old "Incoming Webhook") stopped working in May 2026. Use Workflows
instead.
- [ ] In the channel: **⋯ → Workflows → "Send webhook alerts to a channel"**. Save, then copy the
      webhook URL into `TEAMS_WEBHOOK_URL_<ID>`. Copy the URL the trigger shows *now*: URLs on
      `logic.azure.com` stopped working in most environments in November 2025.
- [ ] Leave the trigger's **Who can trigger the flow** at **Anyone**. alchemica can't sign in to
      Microsoft; the secret in the URL is what protects it.
- [ ] Add a co-owner to the workflow. It belongs to the person who made it, and it stops working
      if that person leaves.
- [ ] Cards post as the Workflows bot. Teams throttles that bot to roughly 25 cards per 5 minutes
      per workflow, so keep `events` short for busy companies.
- [ ] **If cards stop arriving**, check that the workflow is still on. Power Automate may turn off
      a workflow nobody triggered for 90 days (its owners get an email first), and turns off one
      that keeps failing for 14 days. **Send test** on Admin → Integrations checks it. Now and then
      Teams posts a card twice.

### Jobs that start themselves
Automatic starts are off unless both of these are true:
- a company sets a rule in `[workspaces.auto]`
- a person turns them on for themselves in Settings

Jobs started this way still wait for their owner's approval before anything is pushed. They use
the owner's access and budget, and are limited to `[group] auto_start_per_hour` (5) per person.
Only changes made by people in the company count. Changes by bots, Jira Automation, service-desk
customers, or strangers opening issues on a public repository are listed on Admin → Integrations
but never start a job.

```toml
[workspaces.auto]
on = "label"        # "label": adding the label to a ticket assigned to someone starts its job
label = "alchemica" # or on = "assigned", or on = "status" with statuses = ["Selected for Development"]
```

- [ ] **Reachable from the internet:** GitHub and Jira deliver to `https://<domain>/hooks/…`. If
      the dashboard is only open inside your network, let these two in to `/hooks/` alone. Their
      address ranges: GitHub's `hooks` list at `https://api.github.com/meta`, and Atlassian's
      published IP ranges (which add `131.162.88.0/21` from 1 January 2027).
- [ ] **GitHub (once for the group):** in the GitHub App's settings:
  - **Webhook:** Active, URL `https://<domain>/hooks/github`, and a long random secret, which
    you also put in `ALCHEMICA_GITHUB_WEBHOOK_SECRET`.
  - **Permissions & events:** Repository permission **Issues: Read-only**, and subscribe to
    **Issues**.

  Each org that already installed the app must approve the new permission. GitHub doesn't
  retry failed deliveries; redeliver them from the app's *Advanced* tab if alchemica was down.
  There's no test button for an app's webhook: to check it, add the label to a test issue and
  look at Admin → Integrations.
- [ ] **Jira (per company):** a Jira admin creates a webhook (**Settings → System → WebHooks**):
  - **URL:** `https://<domain>/hooks/jira/<id>`
  - **Secret:** use *Generate secret* and put it in `JIRA_WEBHOOK_SECRET_<ID>`. You can't read
    it again later.
  - **Events:** Issue created and Issue updated.
  - **JQL:** limit it to the company's projects, for example `project in (WEB, API)`.

  Jira retries a delivery that failed because alchemica was down for a while, but not one that
  was refused (a wrong secret, say), and it can't resend one later. If a start was missed, make
  the change again: remove the label and add it, or reassign the ticket. alchemica handles each
  delivery once.
- [ ] **Changing a webhook secret without missing deliveries:** put both secrets in the
      variable, new one first (`<new>,<old>`), and run
      `docker compose up -d --force-recreate web worker`. Then change it at GitHub or Jira (in
      Jira, copy the generated secret before you save the webhook), and later remove the old one.
      A secret can't contain a comma.
- [ ] People who want automatic starts turn them on in **Settings → Notifications &
      automation**. Their Atlassian or GitHub account must be connected, since that's how a
      ticket's assignee is matched to them.

## 4. Phones and desktops (optional)

- [ ] **Notifications on people's devices** work once `ALCHEMICA_VAPID_PRIVATE_KEY` is in
      `deploy/.env` (`./setup.sh` adds it). Keep it with the other keys. Changing it turns
      everyone's device notifications off until they turn them on again in Settings.
- [ ] Tell people how to install the app: the account menu → **Install the app** (Chrome, Edge,
      Android), or Safari → Share → **Add to Home Screen** (iPhone, iPad; needed for
      notifications there).
- [ ] **The desktop app:** build it with the *Desktop app* workflow (Mac and Windows) or
      `npm run build` in `desktop/`, and share the installers.
  - People enter the dashboard's address on first run.
  - Sign-in opens in their browser and comes back to the app by itself.
  - Unsigned builds show a warning the first time. Right-click → Open on a Mac, or More info →
    Run anyway on Windows.
  - To avoid the warnings, sign the builds. For a Mac that means an Apple Developer ID and
    notarization (see `.github/workflows/desktop.yml`).

## 5. Running it

| Task | How |
|---|---|
| Status | `docker compose ps` · `docker compose exec worker alchemica doctor --role worker` |
| Logs | `docker compose logs -f web worker` (Caddy: `docker compose logs caddy`) |
| A backup now | `docker compose run --rm backup once` |
| Restore | `./restore.sh $ALCHEMICA_DATA/backups/alchemica-<stamp>.dump` (try it once, on a test machine) |
| Off-site backups | copy `$ALCHEMICA_DATA/backups` to another machine or object storage regularly |
| Upgrade | take a backup, `git pull`, `./setup.sh` |
| More job capacity | raise `max_concurrent_jobs`, or `docker compose up -d --scale worker=2` |
| Change the Anthropic key | edit `.env`, then `docker compose up -d llm-proxy` |
| Rotate the encryption key | set `ALCHEMICA_ENCRYPTION_KEY=<new>,<old>`, then `docker compose up -d web worker` |
| Rotate `ALCHEMICA_SECRET_KEY` | any time: it only signs short-lived sign-in and connect cookies |

**During an upgrade:**
- Database migrations run by themselves when the new version starts.
- Running jobs stop cleanly and are marked failed, with a note to retry. A retry continues
  where the job left off.

**Rotating the encryption key:** new tokens are written with the first key, and both keys can
still read old ones. Remove the old key once people's connections have refreshed. Anyone whose
connection still used the old key will need to reconnect.
