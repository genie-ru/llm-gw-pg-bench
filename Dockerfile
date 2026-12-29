FROM golang:1.24-alpine AS builder
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
RUN go mod tidy && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gateway ./cmd/gateway \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mock-llm ./cmd/mock-llm

FROM alpine:3.21
RUN apk add --no-cache ca-certificates
COPY --from=builder /out/gateway /usr/local/bin/gateway
COPY --from=builder /out/mock-llm /usr/local/bin/mock-llm
ENTRYPOINT ["/usr/local/bin/gateway"]
