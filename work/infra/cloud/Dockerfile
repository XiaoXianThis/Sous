# Sous cloud service (decision 0035). Build context: apps/core.
#   docker build -f ../../work/infra/cloud/Dockerfile -t sous-cloud .   (from apps/core)
# docker-compose.yml in this directory does the same.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/sous ./cmd/sous

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata && adduser -D -H -u 10001 sous && mkdir -p /data && chown sous /data && chmod 700 /data
COPY --from=build /out/sous /usr/local/bin/sous
USER sous
VOLUME /data
EXPOSE 8790
ENTRYPOINT ["/usr/local/bin/sous", "cloud", "--config", "/etc/sous/cloud.yaml"]
