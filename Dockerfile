# Build: pure Go (SQLite driver needs no cgo), so the result is one static binary.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/telegram-mcp ./cmd/telegram-mcp \
    && mkdir -p /out/data

# Run: no shell, no package manager, not root.
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/telegram-mcp /app/telegram-mcp
COPY --from=build --chown=nonroot:nonroot /out/data /data

ENV HOST=0.0.0.0 \
    PORT=8080 \
    DATABASE_PATH=/data/telegram-mcp.db

VOLUME ["/data"]
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/app/telegram-mcp", "health"]
ENTRYPOINT ["/app/telegram-mcp"]
CMD ["serve"]
