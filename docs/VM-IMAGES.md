# VM base images

The `vm` executor boots a per-job overlay of a base image from `<GITPIT_DATA_DIR>/vm/images/<name>.qcow2`.
Jobs pick it with `executor: vm` and `image: <name>` (file name without `.qcow2`). The image must support
cloud-init (any official "cloud image" does). Gitpit does not bundle images; `/admin/runners` lists the ones found.

```sh
cd /data/vm/images        # inside the volume, e.g. docker compose exec gitpit sh
# Ubuntu 24.04 LTS
wget -O ubuntu-24.04.qcow2 https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img
# Debian 12
wget -O debian-12.qcow2 https://cloud.debian.org/images/cloud/bookworm/latest/debian-12-genericcloud-amd64.qcow2
```

Verify the download against the `SHA256SUMS` file next to it on the mirror. Images are never modified (jobs run on
a throwaway overlay), so one file serves any number of jobs. Needs `/dev/kvm` and the `gitpit:vm` image.
