# azure-alb-controller-crds
CRDs for Azure Application Gateway for Containers ALB Controller

Each folder holds the `alb.networking.azure.io` CRDs shipped in that version of the
`mcr.microsoft.com/application-lb/images/alb-controller-crds` image, including the
feature-flagged ones (WAF, IP access rules) from the image's `extra-crds` folder.

## Updating

Download every version that has no folder yet:

```bash
scripts/download_crds.py
```

Download specific versions, replacing existing folders:

```bash
scripts/download_crds.py --force 1.13.1
```

Needs Python 3.9+ (standard library only).
