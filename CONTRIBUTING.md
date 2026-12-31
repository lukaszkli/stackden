# Contributing

You need Go (the version in `go.mod`) and Docker Engine on Linux or WSL2.

```
go test -race ./...                                 # needs a C compiler; without one, leave out -race
CGO_ENABLED=0 go build -o stackden .
./stackden build                                    # den image with your binary inside, tagged stackden:dev
go test -tags e2e -v -timeout 30m ./test -bin "$PWD/stackden"
```

The last command takes 15 to 20 minutes and uses dens named `e2e-*`. For a single test, add for example `-run TestExec`.

A binary built this way uses the image `stackden:dev`. After changing code that runs in dens or in the dashboard, run
`./stackden build` again, then `./stackden upgrade` in your project.

For anything larger than a bug fix, please open an issue first. Changes that need a config file, a background service on
the host or an account will probably be declined.
