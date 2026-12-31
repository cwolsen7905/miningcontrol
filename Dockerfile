# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/miningcontrol ./cmd/miningcontrol

FROM alpine:3.23
RUN apk add --no-cache ca-certificates
COPY --from=build /out/miningcontrol /usr/local/bin/miningcontrol
ENV LISTEN_ADDR=:8080 DATA_DIR=/data
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/miningcontrol"]
