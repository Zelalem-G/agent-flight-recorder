# Docker

Every release from v0.1.0 on has an image for `linux/amd64` and `linux/arm64`:

```sh
docker pull ghcr.io/zelalem-g/agent-flight-recorder:latest
```

`latest` is the newest release, without pre-releases. For CI, choose a fixed version, such as `:v0.1.0`. The versions
are on the [releases page](https://github.com/Zelalem-G/agent-flight-recorder/releases).

The image holds only the binary, runs as a non-root user, and keeps its database in `/data`.

**To see it work first**, run the [Compose demo](../examples/docker-demo): it records an agent, then replays it on a
network without internet access. It needs a clone, but no API key.

## Record

You need an `afr.yaml` in the current folder; start from
[`afr.example.yaml`](https://raw.githubusercontent.com/Zelalem-G/agent-flight-recorder/main/afr.example.yaml).

```sh
docker run --rm --name afr -p 127.0.0.1:8080:8080 -v afr-data:/data -v "${PWD}/afr.yaml:/etc/afr.yaml:ro" ghcr.io/zelalem-g/agent-flight-recorder record -config /etc/afr.yaml -listen 0.0.0.0:8080 -session demo
```

- `-p 127.0.0.1:8080:8080` makes AFR reachable at `http://127.0.0.1:8080`, from your machine only. AFR has no
  authentication.
- `-v afr-data:/data` keeps the recordings in a volume named `afr-data`, which outlives the container.
- `-listen 0.0.0.0:8080` is needed: inside a container, `127.0.0.1` cannot be reached from outside.
- Stop with Ctrl+C or `docker stop afr`, so that the session is ended properly.

## Replay

```sh
docker run --rm --name afr -p 127.0.0.1:8080:8080 -v afr-data:/data -v "${PWD}/afr.yaml:/etc/afr.yaml:ro" ghcr.io/zelalem-g/agent-flight-recorder replay -config /etc/afr.yaml -listen 0.0.0.0:8080 -session demo
```

Replay never calls an upstream. The exit code is 1 if a request missed.

To look at the recordings:

```sh
docker run --rm -v afr-data:/data ghcr.io/zelalem-g/agent-flight-recorder sessions
```

## An agent or a mock on the host

An **agent on the host** uses `http://127.0.0.1:8080`, as without Docker.

A **mock or API on the host** is `host.docker.internal` from inside the container. In `afr.yaml`:

```yaml
routes:
  - name: mock
    prefix: /mock
    upstream: http://host.docker.internal:9090
```

Docker Desktop (Windows, macOS) knows that name. On Linux, add
`--add-host=host.docker.internal:host-gateway` to `docker run`, and let the mock listen on more than
`127.0.0.1`: `afr mock -addr 0.0.0.0:9090`.

## A database file on the host

To use an `afr.db` in the current folder, mount the folder instead of the volume (`-v "$PWD:/data"`). On Linux
the container's user (65532) must be allowed to write there, or run it as yourself with
`--user "$(id -u):$(id -g)"`.

## Build it yourself

```sh
docker build -t afr .
```

Then write `afr` instead of `ghcr.io/zelalem-g/agent-flight-recorder` above. CI builds the image on every push, and
records and replays with it.
