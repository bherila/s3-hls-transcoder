# Static Go binary that shells out to a pinned alpine ffmpeg. The orchestration
# is pure Go (CGO_ENABLED=0 → portable across any Linux host); ffmpeg does the
# transcoding. Multi-arch capable (linux/amd64, linux/arm64) via buildx.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY core ./core
COPY cmd ./cmd
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/transcoder ./cmd/transcoder && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/framegrabber ./cmd/framegrabber && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/hlskeys ./cmd/hlskeys && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/cloudencoder ./cmd/cloudencoder

FROM alpine:3.25
RUN apk add --no-cache ffmpeg ca-certificates tini
COPY --from=build /out/transcoder /usr/local/bin/transcoder
# The frame worker needs the same ffmpeg; run it with
# docker run <image> /usr/local/bin/framegrabber
COPY --from=build /out/framegrabber /usr/local/bin/framegrabber
COPY --from=build /out/hlskeys /usr/local/bin/hlskeys
# Encodes single videos in a cloud (docs/CLOUD_ENCODING.md); run it with
# docker run <image> /usr/local/bin/cloudencoder
COPY --from=build /out/cloudencoder /usr/local/bin/cloudencoder
# tini reaps zombies and forwards SIGTERM so docker stop / k8s drains cleanly.
# The program is the command, because AWS Batch can only replace that.
ENTRYPOINT ["/sbin/tini", "--"]
CMD ["/usr/local/bin/transcoder"]
