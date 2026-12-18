# syntax=docker/dockerfile:1
FROM golang:1.26-bookworm AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ghostteam ./cmd/ghostteam

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/ghostteam /usr/local/bin/ghostteam
VOLUME ["/data"]
EXPOSE 8090

ENTRYPOINT ["/usr/local/bin/ghostteam"]
CMD ["serve", "--whitelist", "/config/whitelist.json", "--db", "/data/ghostteam.db", "--listen", "0.0.0.0:8090"]
