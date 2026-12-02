# effector-github-settings

A Compliance Framework (CCF) effector plugin that makes a GitHub repository's settings match
what a rule asks for, through the GitHub REST API: it removes direct collaborators (except
the ones a rule keeps), cancels their pending invitations, and sets web commit signoff. It runs
under the CCF agent's effector runtime, defaults to a dry-run that only reports what it would
change, and is specified in the API's `docs/effectors/lld/effector-github-settings.md`.
