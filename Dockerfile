# Record and replay in a container. See docs/docker.md.
# The build stage runs on the machine's own platform and cross-compiles, which is
# much faster than emulating the other one. Docker sets BUILDPLATFORM and TARGET*.
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=
ARG DATE=
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X main.version=$VERSION -X main.commit=$COMMIT -X main.date=$DATE" \
    -o /out/afr ./cmd/afr
# An empty directory to copy below: the final image has no shell to make one.
RUN mkdir /out/data

# Certificates and a non-root user (65532), no shell, no package manager.
FROM gcr.io/distroless/static-debian12:nonroot
# Links the published image to its repository on GitHub.
LABEL org.opencontainers.image.source=https://github.com/Zelalem-G/agent-flight-recorder \
      org.opencontainers.image.description="Records and replays the traffic between an AI agent and its APIs" \
      org.opencontainers.image.licenses=MIT
COPY --from=build /out/afr /afr
# A new volume takes its owner from this directory, so afr can write to it.
COPY --from=build --chown=65532:65532 /out/data /data
WORKDIR /data
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/afr"]
CMD ["help"]
