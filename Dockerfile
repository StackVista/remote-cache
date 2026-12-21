ARG BASE_IMAGE=registry.suse.com/bci/bci-micro:15.7@sha256:c60cf022e275c1a40ed6c48bff091a939b32a9417f971ee1b109aa59bd20ae74

FROM registry.suse.com/bci/golang:1.27.5@sha256:ad10fed5242e70ffca7ef344dd57ac075634522ad729c1acb726c5a20bcff759 AS build
ENV GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY internal ./internal
RUN CGO_ENABLED=0 go build -ldflags='-s -w' -o /out/remote-cache .

FROM build AS hashpw
COPY cmd ./cmd
RUN CGO_ENABLED=0 go build -o /out/remote-cache-hashpw ./cmd/remote-cache-hashpw

FROM ${BASE_IMAGE}
COPY --from=build /out/remote-cache /usr/local/bin/remote-cache
ENV LISTEN_ADDR=:3000 \
    STORAGE_BACKEND=s3 \
    USERS_CONFIG_FILE=/etc/remote-cache/users.yaml
USER 65532:65532
EXPOSE 3000
ENTRYPOINT ["/usr/local/bin/remote-cache"]
