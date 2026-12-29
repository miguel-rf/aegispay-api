# syntax=docker/dockerfile:1.7

# Stage 1: Reproducible static Go build (no CGO, stripped debug symbols)
FROM golang:1.27-bookworm AS builder

WORKDIR /src

COPY go.mod go.sum* ./
RUN go mod download

COPY . .

ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" -o /out/aegispay-api ./cmd/api \
 && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o /out/aegispay-cli ./cmd/aegispay-cli

# Stage 2: Minimal distroless runtime (no shell, no curl, no package manager, non-root UID 65532)
FROM gcr.io/distroless/static-debian12:nonroot

WORKDIR /
COPY --from=builder /out/aegispay-api /aegispay-api

EXPOSE 8080
USER nonroot:nonroot

ENTRYPOINT ["/aegispay-api"]
