FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/matching ./cmd/matching

FROM alpine:3.22
RUN adduser -D -u 10001 matching && apk add --no-cache wget
COPY --from=build /out/matching /usr/local/bin/matching
USER matching
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/matching"]
