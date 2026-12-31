"""Custom steps for alchemica, written the zrb way.

alchemica loads this file from next to your alchemica.toml (never from a target repo), so
it can hold logic too complex for TOML. Commands run in the job's worktree and get job
details as environment variables: $ALCHEMICA_KEY, $ALCHEMICA_TITLE, $ALCHEMICA_REPO,
$ALCHEMICA_BRANCH, $ALCHEMICA_BASE, $ALCHEMICA_WORKSPACE, $ALCHEMICA_COMPANY,
$ALCHEMICA_JOB, $ALCHEMICA_PR_URL. LLM steps can use {key}, {title}, {repo}, {company}, ….
"""

from alchemica.tasks import CmdTask, LLMTask, pipeline

# Every company, every repo: a secret scan before anything is pushed.
secrets = CmdTask(
    "secret-scan",
    cmd="gitleaks detect --no-banner --redact --log-opts=\"$ALCHEMICA_BASE..HEAD\"",
    hook="before_publish",
    on_fail="fail",
)

# Only Acme's Go services: vet, then let the agent write the changelog entry.
vet = CmdTask("go-vet", cmd="go vet ./...", hook="after_checks", workspaces=["acme"], on_fail="fix")
changelog = LLMTask(
    "changelog",
    message="Add a line for {key} ({title}) to CHANGELOG.md under 'Unreleased', following the file's style. Commit it.",
    hook="after_checks",
    workspaces=["acme"],
)
vet >> changelog  # changelog only runs if go vet passed

# On demand from the dashboard (▶ preview) or `alchemica step <job> preview`.
preview = CmdTask("preview", cmd="./scripts/deploy-preview.sh \"$ALCHEMICA_BRANCH\"", hook="manual")

pipeline.add(secrets, vet, changelog, preview)
