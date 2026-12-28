# labctl: admin page for the home lab (see main.go)
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go test ./... && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /labctl .

FROM alpine:3
# docker compose for status/restart/apply, wg tools + bash for wg-peer, qrencode for QR
# codes, curl + jq for bootstrap-adguard.sh, git for the ztask board (tasks_orders.go)
RUN apk add --no-cache docker-cli docker-cli-compose wireguard-tools-wg wireguard-tools-wg-quick \
      iproute2 bash libqrencode-tools curl jq git ca-certificates
COPY --from=build /labctl /usr/local/bin/labctl
ENTRYPOINT ["labctl"]
CMD ["serve"]
