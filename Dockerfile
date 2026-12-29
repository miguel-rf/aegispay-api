# syntax=docker/dockerfile:1.7

# Stage 1: Reproducible static Go build (no CGO, stripped symbols, mandatory go.sum)
FROM golang:1.27-bookworm AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download && go mod verify

COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY migrations/ ./migrations/
COPY pkg/ ./pkg/

ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" -o /out/aegispay-api ./cmd/api \
 && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o /out/aegispay-cli ./cmd/aegispay-cli

# Stage 2: Maintained minimal distroless runtime (Debian 13 Trixie, no shell, non-root UID 65532)
FROM gcr.io/distroless/static-debian13:nonroot

WORKDIR /
COPY --from=builder /out/aegispay-api /aegispay-api

EXPOSE 8080
USER nonroot:nonroot

ENTRYPOINT ["/aegispay-api"]
