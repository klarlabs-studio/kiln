# Kiln's own image: ghcr.io/klarlabs-studio/kiln
#
# Note what this image is *not*. It is not the artifact the Glossa dogfood
# produces, and it is not a worker image — kiln runs on a machine that already
# has git, warden, docker and cosign, because those are what it shells out to.
# Running kiln inside this container is for the HTTP surface (kilnd) and for
# operators who mount a socket and a toolchain in deliberately.

# Both base images are pinned by digest, with the tag beside it for the reader
# and for Dependabot, which bumps the pair together (.github/dependabot.yml).
# A tag can be moved under a build; a digest cannot.
# The build stage's Go minor matches go.mod's toolchain line, which is what CI
# and the release binaries build with; internal/arch/toolchain_test.go fails
# when Dependabot moves one without the other.
FROM golang:1.27-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS build

WORKDIR /src

# Dependencies first: they change far less often than the source, so this layer
# survives almost every rebuild.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown

# CGO off and a static link, because the runtime stage is distroless static and
# has no libc to dynamically link against.
ENV CGO_ENABLED=0
RUN go build -trimpath \
      -ldflags "-s -w \
        -X 'go.klarlabs.de/kiln/internal/version.Version=${VERSION}' \
        -X 'go.klarlabs.de/kiln/internal/version.Commit=${COMMIT}' \
        -X 'go.klarlabs.de/kiln/internal/version.Date=${DATE}'" \
      -o /out/kiln ./cmd/kiln \
 && go build -trimpath \
      -ldflags "-s -w \
        -X 'go.klarlabs.de/kiln/internal/version.Version=${VERSION}' \
        -X 'go.klarlabs.de/kiln/internal/version.Commit=${COMMIT}' \
        -X 'go.klarlabs.de/kiln/internal/version.Date=${DATE}'" \
      -o /out/kilnd ./cmd/kilnd

# nonroot: kiln has no reason to be root, and an image that builds other
# people's code is exactly the wrong place to make an exception.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

LABEL org.opencontainers.image.title="kiln" \
      org.opencontainers.image.description="Signed-artifact factory: prove a commit through warden, build it, sign the digest with cosign." \
      org.opencontainers.image.source="https://github.com/klarlabs-studio/kiln" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.vendor="Klarlabs"
LABEL maintainer="Klarlabs <https://github.com/klarlabs-studio/kiln/issues>"

COPY --from=build /out/kiln  /usr/local/bin/kiln
COPY --from=build /out/kilnd /usr/local/bin/kilnd

USER nonroot:nonroot
WORKDIR /workspace

EXPOSE 8088

# No probe in the image, on purpose. The default process is `kiln version`,
# which exits at once, so a probe would only ever see a stopped container; and
# distroless has no shell or curl to run one with. kilnd answers GET /healthz
# on 8088: whoever runs it as a service probes that from the orchestrator
# (an HTTP liveness probe), which needs nothing inside the image. A probe baked
# in here would mark every `kiln watch` or one-shot container unhealthy.
# nox:ignore IAC-341 -- one-shot default process and no shell; kilnd's /healthz is probed by the orchestrator
HEALTHCHECK NONE

ENTRYPOINT ["/usr/local/bin/kiln"]
CMD ["version"]
