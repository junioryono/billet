# Connect GitHub

billet talks to GitHub through a GitHub App it creates for itself. One command creates it, installs it, and writes its identity into your `billet.yaml`.

```bash
billet github-app create --org your-org --config ~/billet.yaml
# or, for a repository:
billet github-app create --repository you/your-repo --config ~/billet.yaml
```

It prints a link to open in your browser (on a remote machine, add `--port 8765` to match your `ssh -L` forward). What you will see there, in order:

1. **Confirm access**, when GitHub asks you to re-authenticate. Creating an App is a sensitive action. **After you confirm, GitHub may show an empty "Create GitHub App" form saying it did not find a manifest: open billet's link again**, and this time it goes straight through.
2. **A name for the App.** Any name nobody on GitHub has used, such as `billet-your-org`. Then **Create GitHub App**.
3. **Install.** For an organization, **All repositories** is fine: the App registers runners, and reads a run's records, logs and artifacts (`actions: read`, below), on whatever it is installed on, and nothing else of a repository. For a repository, choose **Only select repositories** and pick that one repository, because a repository's App holds `administration: write` on whatever it is installed on.

Back in the terminal, the command confirms the installation with GitHub and says where it saved the App's private key. **That key is issued once.** GitHub cannot reissue it, and billet will not overwrite it; back it up with the rest of the deployment ([Backup and restore](../operating/backup-restore-recover.md)).

## What the App can do

| Target | Permissions |
|---|---|
| an organization | metadata (read), organization self-hosted runners (read and write), actions (read) |
| a repository | metadata (read), administration (read and write), actions (read) |

There is no Contents permission, so billet cannot read your repositories' code. `actions: read` lets it read a run's branch and event, which it needs to decide what a job may publish to a cache; the same permission reaches a run's logs and artifacts, which hold whatever a job printed or uploaded. A repository's App needs `administration` because it is the only permission GitHub offers for registering a repository's runners; billet uses it for that and nothing else.

## A second repository of the same account

A personal account has no runner groups, so each of its repositories is a target of its own, and one App serves them all. Run the same command for the next repository, naming the target it becomes:

```bash
billet github-app create --repository you/other-repo --target other-repo --config ~/billet.yaml
```

It creates no second App. It finds the App your config holds for `you`, checks it with GitHub, and, when the new repository is not in that App's installation yet, prints the installation's settings page: under **Repository access**, add the repository and **Save**. The command waits for GitHub to report it, then writes a `targets:` entry naming the App (`app: default`) and nothing else of it, so there is still one key to back up. Each repository keeps its own scale set and its own check that it is private, and every token billet mints for it reaches that repository alone. Your existing tiers are written naming the first repository's target, because a tier with two targets to choose from must name one; add a tier with `target: other-repo` for the new repository's jobs. `--new-app` creates a separate App instead, and `--app NAME` picks one when the config holds several for the account.

## Where the runners appear

For an organization, billet registers its runners in the organization's **Default** runner group, which GitHub creates with every organization and which excludes public repositories unless an owner changes that. billet checks that setting before every job and refuses the job if public repositories are allowed. For a repository, the runners are the repository's own, and billet checks before every job that the repository is private.

## Run only workflows you list

The stricter alternative to `--accept-shared-kernel` is a **trusted pool**: a runner group, other than Default, that you restrict in GitHub to an exact list of workflow files and branches, which billet re-checks before every job. Only an organization has runner groups.

It has a cost to know before you choose it: **GitHub matches each run's own branch against the list, so a pull request's run never matches** (measured 2026-11-30), and neither does a push to a branch you did not list. A trusted pool fits release and deploy workflows on a protected branch, not everyday CI.

1. In the organization: **Settings → Actions → Runner groups → New runner group**. Name it (`billet-trusted`).
2. **Repository access** starts at "Selected repositories" with none selected: click the gear and tick your repository. A group with no repository routes nothing and reports nothing.
3. **Workflow access → Selected workflows → Configure workflows**, enter each workflow as `your-org/your-repo/.github/workflows/release.yml@refs/heads/main`, and **Save**. GitHub accepts only a file that exists at that ref, with no wildcards.
4. **Create group**, then generate the config with the same list:

   ```bash
   billet init --org your-org --runner-group billet-trusted \
     --workflow 'your-org/your-repo/.github/workflows/release.yml@refs/heads/main' \
     --config ~/billet.yaml
   ```

## Next

[Run your first job](first-job.md).
