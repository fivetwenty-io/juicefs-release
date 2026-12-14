# Runtime configs

## JuiceFS volume driver

[`juicefs-volume-driver.yml`](juicefs-volume-driver.yml) is the default runtime-config
for upstream `cf-deployment`. It installs the JuiceFS volume driver on Diego
cells by adding the `juicefs-volume-driver` job to the `diego-cell` instance
group in deployment `cf`, enabling cells to mount
the service-instance directories provisioned by the JuiceFS broker. Adjust the
addon's `include` filters if your CF deployment or cell group has another name.

The driver consumes the shared `juicefs_mount` link from deployment `juicefs`.
That link supplies the filesystem name, backend configuration, credentials, and
trust roots; the cell driver does not need independent backend settings. Deploy
JuiceFS first so this link is available.

Apply the runtime-config with the explicit uploaded JuiceFS release version:

```sh
bosh update-config --type=runtime --name=juicefs -n \
  deployment/runtime-configs/juicefs-volume-driver.yml \
  -v juicefs_release_version="$release_version"
bosh deploy -n -d cf <(bosh manifest -d cf)
```

Updating the runtime-config records the configuration on the director;
redeploying CF installs or updates the addon jobs on the cells.

### Local read cache

Each mounted volume on a Diego cell has its own local disk cache. To change its
size, set `properties` on the `juicefs-volume-driver` **job** in the runtime-config.
For example, to allow 4 GiB per volume:

```yaml
properties:
  juicefs:
    driver:
      cache_size_mib: 4096
```

The default is `1024` MiB; `0` disables the local disk cache. Budget cell disk
space across all volumes mounted there. The setting takes effect when the driver
mounts a volume and does not change the broker mount or service plan quotas.

### Listen port

The driver serves its HTTP API on the loopback interface of each cell, at port
`7591` by default, and publishes that address to Diego in
`/var/vcap/data/voldrivers`. If another volume driver or service on the cells
already uses the port, set `juicefs.driver.listen_port` on the
`juicefs-volume-driver` job to a free port between `1` and `65535`:

```yaml
properties:
  juicefs:
    driver:
      listen_port: 7600
```

The listener and the published address change together when the driver restarts.

### User mapping

The driver mounts every volume with `juicefs mount --all-squash`, which
presents all users on the cell to JuiceFS as one account. This keeps a create
from failing with `EIO` when the caller's host uid is above `2147483647`, such as
`4294967294`, because the SQL metadata engines store user and group IDs in a
signed 32-bit column. The default account is `2000:2000`, the same as the
broker's default `juicefs.broker.directory_uid` and `juicefs.broker.directory_gid`
that own the instance directories. If you change either side, keep them equal:

```yaml
properties:
  juicefs:
    driver:
      all_squash: "3000:3000"
```

Set `juicefs.driver.all_squash` to an empty string to turn the mapping off. Each
ID must be from `1` to `2147483647`; JuiceFS replaces an ID of `0` with the
`nobody` account. The setting takes effect when the driver mounts a volume.

### Background jobs

JuiceFS mounts run background jobs about once an hour, such as trash expiry and
slice cleanup. The mounts on Diego cells start with `--no-bgjob`, so the
full-root mount on the broker VM, which stays up for the life of the service,
owns that work. If you deploy the driver without a `juicefs-volume` mount that
runs the jobs, set `juicefs.driver.background_jobs` on the
`juicefs-volume-driver` job so that something does:

```yaml
properties:
  juicefs:
    driver:
      background_jobs: true
```

The setting takes effect when the driver mounts a volume.

### Azure managed identities

Apply [`operations/use-azure-managed-identities.yml`](operations/use-azure-managed-identities.yml)
to the runtime-config to colocate the Azure PostgreSQL authentication proxy on
each targeted cell and connect the driver's local proxy link. BPM must already
be present on those cells. See [Azure managed identities](../../docs/azure-managed-identities.md)
for backend configuration, required variables, and deployment commands.

## BOSH DNS prerequisite

Install BOSH DNS through the upstream
[`bosh-deployment/runtime-configs/dns.yml`](https://github.com/cloudfoundry/bosh-deployment/blob/main/runtime-configs/dns.yml).
This is separate from the JuiceFS volume-driver runtime-config.

For instant-bosh development environments, DNS is currently embedded only in CF.
Apply [`../operations/misc/ibosh-bosh-dns-fix.yml`](../operations/misc/ibosh-bosh-dns-fix.yml)
to JuiceFS to reuse CF's global DNS certificates. Omit this workaround when the
director already supplies DNS through a runtime-config.

## Standard cf-deployment and instant-bosh

The default runtime-config and CF operations target upstream `cf-deployment`
groups. For instant-bosh's consolidated manifest, use the matching files under
`instant-bosh/`; its `api`, `cc-worker`, and `scheduler` groups are combined as
`control`, while `diego-cell` becomes `compute`. Acceptance and Devbox scripts
select the instant-bosh variants.

Run `scripts/test-deployment` from the repository root to check deployment
operations and runtime-config targets against the checked-in standard CF and
instant-bosh fixtures.
