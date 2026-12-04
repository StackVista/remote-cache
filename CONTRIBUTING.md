# Contributing

Pull requests are welcome. Contributions are accepted under the project's
[Apache License 2.0](LICENSE); no contributor agreement is needed.

A maintainer approves workflow runs for pull requests from outside contributors.

Before opening a pull request, run `go test -race ./...` and `go vet ./...`. For
chart changes, also lint and validate the chart:

```sh
scripts/ci/install-tools.sh
export PATH="$PWD/.bin:$PATH"
helm lint --strict deploy/helm/remote-cache --set storage.s3.bucket=ci --set users.existingSecret=ci
helm template remote-cache deploy/helm/remote-cache --set storage.s3.bucket=ci \
  --set users.existingSecret=ci | kubeconform -strict -summary
```

CI runs further value combinations; see `.github/workflows/ci.yml`.
