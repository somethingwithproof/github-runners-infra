# Alerts and cost cleanup

Two jobs for the server that runs the controllers.

| Job | When | What it does |
| --- | --- | --- |
| `runner-watch@<pool>` | every 5 minutes | Reports self-hosted jobs that wait longer than `MAX_QUEUE_MINUTES`, a runner version that GitHub will soon refuse, and repositories that it could not read three times in a row. It reports once when a problem starts and once when it ends. |
| `delete-test-droplets` | every day | Deletes DigitalOcean droplets that have the tag `ephemeral` and are older than 24 hours. |

The watcher asks GitHub which jobs are waiting, so it also notices a stopped
controller. It cannot report anything if the whole server is down.

## Which droplets are deleted

Give every temporary droplet the tag `ephemeral` when you create it:

```sh
doctl compute droplet create my-test --tag-name ephemeral --size s-1vcpu-1gb --image ubuntu-24-04-x64 --region nyc3
```

A deleted droplet cannot be restored. The job never deletes a droplet without
that tag, or one that also has a tag such as `production` (in any capitalization), `staging`, `env:...`,
`managed:...`, `role:...` or `runner-controller-...`. To keep a test droplet for
longer, remove the tag. Change the tag or the age limit with `TEST_DROPLET_TAG`
and `TEST_DROPLET_MAX_HOURS`.

## Install

1. In the private repository that should receive the alerts, add a workflow
   `runner-alert.yml` on the `main` branch. It needs a `workflow_dispatch` trigger
   with the text inputs `state` (`open` or `resolved`), `title` and `body`, and the
   permission `issues: write`. Run it on `ubuntu-latest`, not on these runners.
   The GitHub App must be installed on that repository with `actions: write`,
   which the controller already needs.
2. Install these files on the server:

   | File | Destination | Owner and mode |
   | --- | --- | --- |
   | `scripts/runner-watch.sh` | `/usr/local/bin/runner-watch` | root, 0755 |
   | `scripts/delete-test-droplets.sh` | `/usr/local/bin/delete-test-droplets` | root, 0755 |
   | `scripts/check-runner-version.sh` | `/usr/local/bin/check-runner-version` | root, 0755 |
   | `deploy/watch/*.service`, `deploy/watch/*.timer` | `/etc/systemd/system/` | root, 0644 |
   | settings based on `deploy/watch/watch-env.example` | `/etc/github-runners/watch-env` | root, 0600 |

   The watcher also reads `/etc/github-runners/<pool>-env`, the settings file of
   the controller. The cleanup reads the DigitalOcean token from
   `/etc/github-runners/private-pool-env`.
3. As root, see which droplets the cleanup would delete:

   ```sh
   systemctl daemon-reload
   systemd-run --pipe --wait --uid=webhook \
     --property=EnvironmentFile=/etc/github-runners/private-pool-env \
     --property=EnvironmentFile=/etc/github-runners/watch-env \
     /usr/local/bin/delete-test-droplets --dry-run
   ```

4. Start both jobs. Use one watcher for each pool:

   ```sh
   systemctl enable --now runner-watch@private-pool.timer delete-test-droplets.timer
   systemctl start runner-watch@private-pool.service
   journalctl -u 'runner-watch@*' -u delete-test-droplets -n 20
   ```

## Test the alert

Set `MAX_QUEUE_MINUTES=1` in `watch-env` and start a workflow on the runners. A
droplet takes about two minutes to start, so run
`systemctl start runner-watch@private-pool.service` about 90 seconds later. It
should open an issue. Run it again when the job has started, and the issue should
close. Then set the value back to 10.

An alert is sent once. If the alert workflow itself fails, it is not repeated, so
check that workflow after the test.
