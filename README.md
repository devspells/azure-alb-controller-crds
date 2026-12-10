# azure-alb-controller-crds
CRDs for Azure Application Gateway for Containers ALB Controller

There is one folder per feature version (`major.minor`, e.g. `1.11`). It holds the
`alb.networking.azure.io` CRDs of the latest patch release of that feature version from the
`mcr.microsoft.com/application-lb/images/alb-controller-crds` image, including the
feature-flagged ones (WAF, IP access rules) from the image's `extra-crds` folder.
Patch releases do not change the CRD schemas (at most description texts).

## Updating

Versions before 1.0 are not included.

Download every feature version that has no folder yet (run from the repository root):

```bash
go run ./cmd/download-crds
```

Refresh feature versions with their latest patch release, replacing existing folders:

```bash
go run ./cmd/download-crds -force 1.13
```

Needs Go 1.27 (the `go` command fetches the toolchain if an older one is installed).
Registry access, digest verification and layer flattening come from
[go-containerregistry](https://github.com/google/go-containerregistry).
