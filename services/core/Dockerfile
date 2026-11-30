FROM golang:1.26.1-bookworm@sha256:ab3d6955bbc813a0f3fdf220c1d817dd89c0b3f283777db8ece4a32fe7858edd AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY migrations ./migrations
COPY services/core ./services/core
RUN CGO_ENABLED=0 go build -trimpath -o /out/core ./services/core/cmd/core \
    && CGO_ENABLED=0 go build -trimpath -o /out/rowanctl ./services/core/cmd/rowanctl

FROM alpine:3.23.3@sha256:25109184c71bdad752c8312a8623239686a9a2071e8825f20acb8f2198c3f659
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/core /out/rowanctl /usr/local/bin/
RUN mkdir -p /var/lib/rowan/artifacts /var/lib/rowan/snapshots \
    && chown 10001:10001 /var/lib/rowan/artifacts /var/lib/rowan/snapshots
ENV ROWAN_ARTIFACT_DIR=/var/lib/rowan/artifacts \
    ROWAN_SNAPSHOT_DIR=/var/lib/rowan/snapshots
USER 10001:10001
EXPOSE 8080
CMD ["core"]
