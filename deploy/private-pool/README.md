# Runner pool for private repositories

Settings for a controller that serves private repositories only. It can run on
the same server as the Kadupul and Mantl controllers, with its own binary,
settings, state, network and firewall.

## Settings

| Setting | Value | Reason |
| --- | --- | --- |
| `CONTROLLER_ID` | `private-pool` | Tags the droplets that this controller owns. |
| `ALLOWED_REPOSITORIES` | private repositories only | The controller answers `ignored` for any other repository and logs nothing, so its jobs stay queued. |
| `ALLOWED_LABELS` | `self-hosted,Linux,X64` | A job that asks for any other label is refused with a 403 and a log line. |
| `MAX_LIVE_RUNNERS` | 20 | More jobs wait in the state file. The DigitalOcean account limit is shared by all pools. |
| `MAX_ATTEMPTS` | 20 | About 40 minutes of retries. With the default of 5, a job is given up after about 75 seconds, which is too short when DigitalOcean has no capacity for the size. |
| `MAX_RUNNER_AGE` | 4h | Longer than the 3-hour shutdown timer inside each droplet. |
| `DO_REGION` | `nyc3` | On 27 December 2026, a 3.3 GB GitHub Actions cache downloaded at about 4 MB/s in `sfo3` and about 18 MB/s in `nyc3`. Download links expire after about 10 minutes, so large caches failed in `sfo3`. `DO_VPC_UUID` must be a VPC in the same region. |
| `CLOUD_INIT_PATH` | the Mantl template | It has `sudo`, Docker, Compose and buildx. `runner.yaml.tmpl` gives jobs no `sudo`. |

Jobs that run longer than 3 hours need a higher `RUNNER_DEADMAN_MINUTES` and
`MAX_RUNNER_AGE`. The Mantl template does not install Chef Workstation.

## Public repositories

Leave `ALLOWED_PUBLIC_REPOSITORIES` empty. If it has any entry, the controller
checks the origin of every run, including runs in private repositories, and
accepts only push, schedule, manual and same-repository pull request events. It
would refuse merge queue runs. Public repositories should use GitHub-hosted
runners or a pool of their own.

## Runner version

GitHub stops giving jobs to a runner version 63 days after a newer one becomes
available. Droplets then start and power off again, jobs stay queued, and the log
repeats `failed reconciliation; queued a replacement`. Check the installed
settings at least once a month, as root on the server. The script needs `curl` and
`jq`:

```sh
check-runner-version /etc/github-runners/private-pool-env
```

It fails when a newer release is more than 30 days old. Then update
`RUNNER_VERSION` and `RUNNER_SHA256` together and restart the service while no
job is running. The checksum is on the
[release page](https://github.com/actions/runner/releases).

## Install

1. Check the `runs-on` of every workflow in the listed repositories against
   `ALLOWED_LABELS`.
2. In DigitalOcean, create a VPC in `nyc3` and a firewall for the tag
   `runner-controller-private-pool`. Give it no inbound rules, and allow outbound
   HTTP, HTTPS and DNS. The controller creates no droplets if the firewall has
   inbound rules or lacks the tag. It does not check the outbound rules.
   The main README says never to allow general HTTP egress. This pool is an
   exception, as the Kadupul and Mantl pools are, because container builds fetch
   signed Debian packages over HTTP. Leave HTTP out if no job needs it.
3. Check that the DigitalOcean token has the scopes listed in the
   [main README](../../README.md). They include `vpc:read` and `firewall:read`.
4. Build the controller from a reviewed commit and test it:

   ```sh
   go test ./...
   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o private-pool-webhook ./cmd/webhook
   ```

   Do not use `make deploy`. It installs over `webhook.service`, its binary and
   its template.
5. On the server, create `/opt/github-runners-private-pool/cloud-init/` and
   install these files:

   | File | Destination | Owner and mode |
   | --- | --- | --- |
   | `private-pool-webhook` | `/usr/local/bin/private-pool-webhook` | root, 0755 |
   | `cloud-init/runner-mantl.yaml.tmpl` | `/opt/github-runners-private-pool/cloud-init/` | root, 0644 |
   | `deploy/private-pool/webhook.service` | `/etc/systemd/system/private-pool-webhook.service` | root, 0644 |
   | `scripts/check-runner-version.sh` | `/usr/local/bin/check-runner-version` | root, 0755 |
   | settings based on `env.example` | `/etc/github-runners/private-pool-env` | webhook, 0600 |

6. Start the service and check that it stays up:

   ```sh
   systemctl daemon-reload
   systemctl start private-pool-webhook
   curl -fsS --retry 10 --retry-connrefused http://127.0.0.1:8084/health
   journalctl -u private-pool-webhook -n 20
   ```

   The health check does not test the network, the firewall or the right to
   create droplets. Only a real job does.
7. The installation router sends this installation's jobs to port 8080. Set
   `LISTEN_ADDR` to `127.0.0.1:8080` when the pool should receive them. Only one
   service can use that port. Then apply the change and start the service at every
   boot:

   ```sh
   systemctl enable private-pool-webhook
   systemctl restart private-pool-webhook
   curl -fsS --retry 10 --retry-connrefused http://127.0.0.1:8080/health
   ```

## Test

Set `MAX_ATTEMPTS` to 5 for the first tests. A droplet that never registers is
replaced after `RUNNER_REGISTRATION_TIMEOUT` and counts as an attempt, so with 20 a
broken template could use 20 droplets for one job. Cancelling the run stops it.
Afterwards, set it back to 20 and restart the service.

1. Start one small manual workflow. Check that its job runs, that the droplet has
   the pool's tag, and that the droplet is gone afterwards.
2. Run a job that uses `sudo`, a service container and buildx.
3. Start a workflow with more than 10 parallel jobs. Every job must get a runner.
4. Check the log for refused labels, and GitHub for jobs that stay queued.

## Limits

GitHub does not resend a delivery that fails. If the service was down, redeliver
it in the GitHub App's settings under Advanced, or rerun the job. A job that uses
up `MAX_ATTEMPTS` also needs a rerun.
