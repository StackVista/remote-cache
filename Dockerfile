FROM registry.suse.com/bci/golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY internal ./internal
RUN CGO_ENABLED=0 go build -ldflags='-s -w' -o /out/cache-nx .

FROM registry.suse.com/bci/bci-micro:15.6
COPY --from=build /out/cache-nx /usr/local/bin/cache-nx
ENV LISTEN_ADDR=:3000 \
    STORAGE_BACKEND=s3 \
    USERS_CONFIG_FILE=/etc/cache-nx/users.yaml
USER 65532:65532
EXPOSE 3000
ENTRYPOINT ["/usr/local/bin/cache-nx"]
