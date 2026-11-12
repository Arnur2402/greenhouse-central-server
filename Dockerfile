# syntax=docker/dockerfile:1
# Один образ с двумя бинарниками: server (по умолчанию) и simulator.

FROM --platform=$BUILDPLATFORM golang:1-alpine AS build
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X central-server/internal/config.Version=$VERSION" -o /out/ ./cmd/... \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/server /out/simulator /usr/local/bin/
COPY --from=build --chown=nonroot:nonroot /out/data /data
ENV HTTP_ADDR=:8080 DB_PATH=/data/central.db
VOLUME /data
EXPOSE 8080
USER nonroot
ENTRYPOINT ["/usr/local/bin/server"]
