# syntax=docker/dockerfile:1

FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
# nodynamic: always use the WebP encoder built into the binary.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -tags nodynamic -trimpath \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/eve-image-server ./cmd/eve-image-server

FROM gcr.io/distroless/static-debian13:nonroot
# The pack comes first, in its own layer. It changes only when task mirror
# rewrites it, so a code-only release rebuilds and pushes just the binary.
COPY data/images.pack /data/images.pack
COPY data/manifest.json /data/manifest.json
COPY --from=build /out/eve-image-server /eve-image-server
EXPOSE 8080 9090
ENTRYPOINT ["/eve-image-server"]
