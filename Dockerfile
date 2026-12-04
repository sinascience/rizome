# rizome CLI image. The scratch database runs as a sibling container on the
# default bridge network, so mount the Docker socket:
#   docker run --rm -v /var/run/docker.sock:/var/run/docker.sock \
#     -v "$PWD:/work" -w /work ghcr.io/sinascience/rizome check
# Targets (--db) must be reachable from inside the container.
FROM golang:1.26-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X github.com/sinascience/rizome/internal/cli.Version=${VERSION}" \
      -o /rizome ./cmd/rizome

FROM alpine:3.21
RUN apk add --no-cache docker-cli ca-certificates
COPY --from=build /rizome /usr/local/bin/rizome
ENV RIZOME_SCRATCH_NETWORK=container
ENTRYPOINT ["rizome"]
