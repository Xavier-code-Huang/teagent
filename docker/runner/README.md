# Gitea Actions runner image

`Dockerfile` here builds the worker image used by `act_runner` for Gitea
Actions in this environment. It extends `catthehacker/ubuntu:act-latest`
with the internal APT mirror, a Go compiler, the standard `/opt/tools`
toolchain env vars, and a `build:1003:100` user matching host ownership.

## Build

```bash
cd docker/runner
docker build -t teagent/act-runner:latest .
```

## Wire into act_runner

In the runner's `config.yaml`, point its labels at this image and
bind-mount the host's `/opt/tools` (read-only is fine):

```yaml
runner:
  labels:
    - "ubuntu-latest:docker://teagent/act-runner:latest"

container:
  options: "-v /opt/tools:/opt/tools:ro"
  # If you also want AOSP source visibility, mount it too:
  # options: "-v /opt/tools:/opt/tools:ro -v /mnt/ssd/repos:/mnt/ssd/repos:ro"
```

Restart the runner; new jobs picked up under `ubuntu-latest` use this image.

## Refresh

When `/opt/tools` gains a new tool that needs an extra env var, edit the
`Dockerfile`, rebuild, and the next job picks up the new image (act_runner
re-pulls per job by default; configure `pull = false` if you want it stable).

When the APT mirror URL changes, edit the `sed` in section 1, rebuild.
