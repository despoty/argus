# syntax=docker/dockerfile:1
# Argus panel image: argus-server + the agent binaries it hands out to your servers.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ENV CGO_ENABLED=0
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/argus-server ./cmd/argus-server \
 && for a in amd64 arm64; do \
      GOOS=linux GOARCH=$a go build -trimpath -ldflags="-s -w" -o /out/dist/argus-agent-linux-$a ./cmd/argus-agent; \
    done \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.title="Argus" \
      org.opencontainers.image.description="Lightweight, security-first server monitoring panel" \
      org.opencontainers.image.licenses="Apache-2.0"
COPY --from=build /out/argus-server /usr/local/bin/argus-server
COPY --from=build /out/dist /opt/argus/dist
COPY --from=build --chown=65532:65532 /out/data /data
ENV ARGUS_LISTEN=0.0.0.0:8650 \
    ARGUS_DATA=/data \
    ARGUS_DIST=/opt/argus/dist
VOLUME /data
EXPOSE 8650
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/argus-server"]
