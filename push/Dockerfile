# Builds the push service only. Context is apps/host: fly deploy -c push/fly.toml
FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal internal
COPY push push
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/push ./push

FROM alpine:3.21
RUN apk add --no-cache ca-certificates su-exec \
 && adduser -D -u 10001 push
COPY --from=build /out/push /usr/local/bin/push
EXPOSE 8080
# The volume mounts root-owned; hand it to the push user, then drop root.
ENTRYPOINT ["/bin/sh", "-c", "chown -R push /data && exec su-exec push /usr/local/bin/push"]
