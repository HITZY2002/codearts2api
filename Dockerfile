FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -o /out/codearts2api ./cmd/server && \
    CGO_ENABLED=0 go build -o /out/codearts2api-login ./cmd/login && \
    CGO_ENABLED=0 go build -o /out/codearts2api-credit ./cmd/credit && \
    CGO_ENABLED=0 go build -o /out/codearts2api-apply ./cmd/apply

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=build /out/ /usr/local/bin/
COPY config.example.json ./config.example.json
VOLUME ["/app/auths", "/app/data"]
EXPOSE 7866
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 CMD wget -qO- http://127.0.0.1:7866/healthz >/dev/null || exit 1
CMD ["codearts2api", "-config", "config.json"]
