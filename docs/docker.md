# Docker

No image is published. Build it from a clone:

```sh
docker build -t afr .
```

The image holds only the binary, runs as a non-root user, and keeps its database in `/data`. CI builds
it, records into a volume and reads the session back.

## Record

```sh
cp afr.example.yaml afr.yaml
docker run --rm --name afr -p 127.0.0.1:8080:8080 \
  -v afr-data:/data -v "$PWD/afr.yaml:/data/afr.yaml:ro" \
  afr record -listen 0.0.0.0:8080 -session demo
```

- `-listen 0.0.0.0:8080` is needed: inside a container, `127.0.0.1` cannot be reached from outside.
- `-p 127.0.0.1:8080:8080` keeps the port private to your machine. AFR has no authentication.
- Stop with Ctrl+C or `docker stop afr`, so that the session is ended properly.

## Replay

```sh
docker run --rm --name afr -p 127.0.0.1:8080:8080 \
  -v afr-data:/data -v "$PWD/afr.yaml:/data/afr.yaml:ro" \
  afr replay -listen 0.0.0.0:8080 -session demo
```

Replay never calls an upstream. The exit code is 1 if a request missed.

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
