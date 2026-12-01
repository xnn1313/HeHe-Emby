FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/nova-server ./cmd/nova-server

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata libwebp postgresql17 ffmpeg
COPY --from=build /out/nova-server /usr/local/bin/nova-server
ENV NOVA_CONFIG_DIR=/config NOVA_SERVER_ADDR=:8096
VOLUME ["/config"]
EXPOSE 8096 5432
ENTRYPOINT ["nova-server"]
