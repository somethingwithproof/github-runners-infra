# Runner pool for private repositories

This plan replaces the original controller, `webhook.service`, on port 8080. It
has not been carried out.

The original controller runs a build from before durable job state. It works on
at most 10 jobs at a time and answers 503 to the rest. GitHub does not resend a
failed delivery by itself, so those jobs wait until someone cancels and reruns
them. The current controller saves each job to disk before it answers. Jobs over
the runner limit wait in that file.

The new controller is a separate service with its own binary, settings, state,
network and firewall. The original files stay in place, so a rollback starts the
old service again.

## Settings

| Setting | Value | Reason |
| --- | --- | --- |
| `CONTROLLER_ID` | `private-pool` | Tags the droplets that this controller owns. |
| `ALLOWED_REPOSITORIES` | private repositories only | The list on the server is long and mostly unused. Copy only the repositories whose workflows still ask for `self-hosted`. |
| `MAX_LIVE_RUNNERS` | 20 | The original controller handled 10 jobs at a time. The account limit is 100 droplets, shared with the Kadupul (32) and Mantl (4) pools. |
| `MAX_RUNNER_AGE` | 4h | Longer than the 3-hour shutdown timer inside each droplet. |
| `CLOUD_INIT_PATH` | the Mantl template | It has `sudo`, Docker, Compose and buildx. `runner.yaml.tmpl` no longer gives jobs `sudo`. |

Jobs that run longer than 3 hours need a higher `RUNNER_DEADMAN_MINUTES` and
`MAX_RUNNER_AGE`. The Mantl template does not install Chef Workstation, which the
original template did.

## Public repositories

Leave `ALLOWED_PUBLIC_REPOSITORIES` empty. If it has any entry, the controller
checks the origin of every run, including runs in private repositories, and
accepts only push, schedule, manual and same-repository pull request events. It
would refuse merge queue runs. Public repositories should use GitHub-hosted
runners or a pool of their own.

Move any public repository off the original pool before the switch.

## Prepare

These steps do not affect running jobs.

1. In DigitalOcean, create a VPC in `sfo3` and a firewall for the tag
   `runner-controller-private-pool`. Give it no inbound rules, and allow outbound
   HTTP, HTTPS and DNS. The controller creates no droplets if the firewall has
   inbound rules or lacks the tag. It does not check the outbound rules.
2. Build the controller from a reviewed commit and test it:

   ```sh
   go test ./...
   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o private-pool-webhook ./cmd/webhook
   ```

   Do not use `make deploy`. It overwrites the original binary, and the original
   settings do not work with the new version.
3. On the server, install these files:

   | File | Destination | Owner and mode |
   | --- | --- | --- |
   | `private-pool-webhook` | `/usr/local/bin/private-pool-webhook` | root, 0755 |
   | `cloud-init/runner-mantl.yaml.tmpl` | `/opt/github-runners-private-pool/cloud-init/` | root, 0644 |
   | `deploy/private-pool/webhook.service` | `/etc/systemd/system/private-pool-webhook.service` | root, 0644 |
   | settings based on `env.example` | `/etc/github-runners/private-pool-env` | webhook, 0600 |

   Copy the secrets on the server, from `/etc/github-runners/env`. Do not
   transfer them.
4. Run `systemctl daemon-reload`, start `private-pool-webhook` on port 8084 and
   check `curl -fsS http://127.0.0.1:8084/health`. No webhooks reach this port,
   so it creates no runners. Stop it again.

## Switch

Choose a time when no jobs are running or queued. The pause lasts from step 3 to
step 4.

1. Check that no droplets of the original controller remain. They report to
   `/callback/destroy` when they finish, and the new controller does not have
   that address, so a droplet left over would keep running and cost money.
2. Set `LISTEN_ADDR` to `127.0.0.1:8080` in `private-pool-env`.
3. Run `systemctl disable --now webhook.service`.
4. Run `systemctl enable --now private-pool-webhook` and check
   `curl -fsS http://127.0.0.1:8080/health`. The installation router and Caddy
   need no change.
5. In the GitHub App's settings, under Advanced, redeliver any delivery that
   failed during the pause.

## Test

1. Start one small manual workflow. Check that its job runs, that the droplet has
   the new tag, and that the droplet is gone afterwards.
2. Run a job that uses `sudo`, a service container and buildx.
3. Start a workflow with more than 10 parallel jobs. Every job must get a runner
   without a rerun. This is the case that failed before.
4. Check the service log for refused labels or repositories.

## Roll back

1. Stop new jobs from starting, and wait until the droplets with the new tag are
   gone. If some remain, set `LISTEN_ADDR` back to `127.0.0.1:8084` and restart
   the new service, so that it can still remove them.
2. If the new service still uses port 8080, run
   `systemctl disable --now private-pool-webhook`.
3. Run `systemctl enable --now webhook.service` and check its health address.
4. Rerun jobs that were waiting. The original controller does not know them.

Keep the original binary, settings and template until the new pool has run for
at least a week. Then remove them, and also remove the `/callback/destroy` route
from Caddy.

## Remaining limits

A delivery that never reaches the server, or gets an error because the disk or
the service fails, is still not resent. Redeliver it in the GitHub App's
settings, or rerun the job.
