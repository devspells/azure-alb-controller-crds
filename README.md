# azure-alb-controller-crds
CRDs for Azure Application Gateway for Containers ALB Controller

Each folder holds the `alb.networking.azure.io` CRDs shipped in that version of the
`mcr.microsoft.com/application-lb/images/alb-controller-crds` image, including the
feature-flagged ones (WAF, IP access rules) from the image's `extra-crds` folder.

## Updating

Versions before 1.0.0 are not included.

Download every version that has no folder yet (run from the repository root):

```bash
go run ./cmd/download-crds
```

Download specific versions, replacing existing folders:

```bash
go run ./cmd/download-crds -force 1.13.1
```

Needs Go 1.27 (the `go` command fetches the toolchain if an older one is installed).
Registry access, digest verification and layer flattening come from
[go-containerregistry](https://github.com/google/go-containerregistry).
