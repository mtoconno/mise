# syntax=docker/dockerfile:1

# ---- build: a fully static binary (pure-Go SQLite and D-Bus Bluetooth) ----
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mise ./cmd/mise

# ---- runtime ----
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/mise /mise

# The database lives in /data. Mount a host folder or named volume there so
# cook history survives container restarts and rebuilds.
ENV MISE_ADDR=:8080 \
    MISE_DB=/data/mise.db \
    MISE_SOURCE=none
VOLUME ["/data"]
EXPOSE 8080
USER nonroot:nonroot
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/mise", "health"]
ENTRYPOINT ["/mise"]
CMD ["serve"]
