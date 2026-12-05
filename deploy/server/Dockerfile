# Zyphron's server as a container, for self-deploy: project zyphron, service
# server, released blue-green by Zyphron itself with the agent as keeper.
# Build from the repository root: docker build -f deploy/server/Dockerfile .
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/MeghVyas3132/Zyphron-OSS/internal/version.Version=${VERSION}" \
    -o /zyphron ./cmd/zyphron

# Runs as root inside the container: it reads /etc/zyphron/secrets (root-only
# on the host: the Postgres password, the master key) and BuildKit's socket,
# as the host-installed server does. Distroless: no shell, no package manager.
FROM gcr.io/distroless/static-debian12
COPY --from=build /zyphron /zyphron
EXPOSE 7800
ENTRYPOINT ["/zyphron", "server"]
