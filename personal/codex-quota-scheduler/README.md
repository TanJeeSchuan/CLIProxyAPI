# Codex quota scheduler

This fork loads the [upstream scheduler](https://github.com/JefferyZhang2019/cpa-plugin-codex-quota-scheduler/tree/v0.3.2) from the mounted plugin directory. Rebuilding the proxy image alone leaves the installed scheduler unchanged.

Usage feedback can give an account outside the scheduler's roster an overdue quota reset. The refresh loop then wakes immediately, lists accounts and skips the account that triggered the wake. The patch uses the same roster for deadlines and due accounts once the host has supplied it. It keeps the observation available if the account joins the roster.

## Build

From the repository root, build the pinned plugin and run its tests and `go vet` in Debian Bookworm.

```sh
mkdir -p .scratch/quota-plugin
docker buildx build --platform linux/amd64 \
  --output type=local,dest=.scratch/quota-plugin \
  personal/codex-quota-scheduler
```

The output contains `codex-quota-scheduler-v0.3.2+personal.1.so` and the upstream MIT license. Keep them together when distributing the binary.

## Install and roll back

1. Back up the config and current plugin outside the plugin directory. The host can delete unselected versions.
2. Copy the new library to `plugins/linux/amd64/` under its versioned name. Set `plugins.configs.codex-quota-scheduler.store.version` to `0.3.2+personal.1`. For a single-file config bind mount, write the change in place.
3. Verify the loaded version and enabled state through `GET /v0/management/plugins`, then check scheduler status and authenticated `GET /v1/models`.
4. To roll back, restore the previous library first, restore its version pin and repeat the checks.
