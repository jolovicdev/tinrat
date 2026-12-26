FROM --platform=$BUILDPLATFORM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum *.go ./
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -ldflags=-s -o /image/tinrat .
# New Docker volumes take their owner from these folders.
RUN mkdir /image/data /image/backups

FROM scratch
COPY --from=build --chown=65532:65532 /image /
USER 65532:65532
EXPOSE 7070
ENTRYPOINT ["/tinrat"]
