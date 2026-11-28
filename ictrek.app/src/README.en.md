# Nowen Video User Guide

When upgrading, keep the app storage and select `amd-cpu` for `amd` or `arm-cpu` for `arm`, and `jetson-orin` for `l4t`. Supply the new `profiles` explicitly when upgrading over the VOS API. Select the matching old Profile on rollback. Application APIs stay the same.

In VOS, open **Application Management → App Drawer → V-Cine → API documentation**.

Nowen Video is a self-hosted media service for organizing and playing your home video library.

## Installation & Access

During installation, choose the profile matching your VOS host: `AMD64`, generic `ARM64`, or `jetson-orin` for Jetson devices. After installation, open it from the VOS sidebar:

```text
Nowen Video
```

## Data Directory

The default host persistence root is:

```text
/data/vos_workspace/nowen
```

Layout:

```text
/data/vos_workspace/nowen/
├── data/   # SQLite database, config, and login keys
├── cache/  # transcoding cache
└── media/  # optional VOS-managed media directory; /media inside the container
```

The first user registered on first launch becomes the administrator. The library can point at the in-container `/media` directory, or at a supported remote storage configured inside the app.

On VOS with Traefik v3, opening the app root directly in a browser redirects to its VOS page. Embedded pages and API requests use their existing routes.
