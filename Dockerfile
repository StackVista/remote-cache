ARG BASE_IMAGE=registry.suse.com/bci/bci-micro:15.7@sha256:8415009d94ac3f2e919c941e57d086cb710a93cbfac3a42a647b546c74fc9a05

FROM registry.suse.com/bci/golang:1.26.10@sha256:87dde729781b5347dbd4a5a3d4e084e906c3112b71b51095d9f74a46147de25c AS build
ENV GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY internal ./internal
RUN CGO_ENABLED=0 go build -ldflags='-s -w' -o /out/remote-cache .

FROM ${BASE_IMAGE}
COPY --from=build /out/remote-cache /usr/local/bin/remote-cache
ENV LISTEN_ADDR=:3000 \
    STORAGE_BACKEND=s3 \
    USERS_CONFIG_FILE=/etc/remote-cache/users.yaml
USER 65532:65532
EXPOSE 3000
ENTRYPOINT ["/usr/local/bin/remote-cache"]
