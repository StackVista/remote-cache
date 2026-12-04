# Contributing

Pull requests are welcome. Contributions are accepted under the project's
[Apache License 2.0](LICENSE); no contributor agreement is needed.

CI workflows on pull requests from forks run only after a maintainer approves
them.

Before opening a pull request, run `go test -race ./...` and `go vet ./...`. For
chart changes, also run the Helm lint and kubeconform steps from
`.github/workflows/ci.yml`.
