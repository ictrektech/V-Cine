# Nowen Video User Guide

## Offline startup

Once installation has completed and the images are present locally, booting or restarting the app offline reuses those images, and the platform stops contacting the external registry (all three profile services pin `pull_policy: missing`).

Whether the app starts is still decided by the platform's external-resource readiness gate: containers start only after required resources such as the app storage and the media library path are ready and the platform has created the `/var/run/vos/apps/com.ictrek.v-cine` runtime directory. The app package does not create that directory itself and does not disable the gate, so data is not written to the system disk before the storage volume is mounted. Local dependencies such as PGV, V-Scheduler, and the video scene-detection and structuring services must still be ready, and the target images must be prepared before first installation or an upgrade.

This startup behavior does not change V-Cine API paths, authentication, requests, or responses.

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
