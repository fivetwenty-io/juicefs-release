# Returning JuiceFS space to the object store

Every service instance lives in one shared JuiceFS filesystem, so space that one instance leaves behind takes room from all the others. This page explains where JuiceFS holds on to deleted data, which release properties control that, what deprovisioning frees, and how to check and reclaim space by hand.

## Where deleted data waits

JuiceFS keeps deleted data in three places before it frees the objects behind it.

- **Trash files**

  When trash is on, a removed file moves into the hidden `/.trash` directory at the filesystem root and stays there for `TrashDays` days.

- **Trash slices**

  When a file is overwritten or compacted, the old slices stop being visible but stay in the metadata as delayed slices for the same number of days. A workload that rewrites a large disk image in small blocks can leave trash slices behind that add up to more than the image's own size.

- **Pending deletes**

  A file that is removed while a client still has it open waits until the last client closes it, or until its session is cleaned up.

Trash expiry, delayed slice cleanup, and stale session cleanup are background jobs. A mount runs them about once an hour, unless it was started with `--no-bgjob`.

## Release defaults

| Property | Job | Default | Effect |
| --- | --- | --- | --- |
| `juicefs.volume.trash_days` | `juicefs-volume`, `format-volume` | `0` | Trash retention in days. `0` turns trash off, so removed files and replaced slices are freed within seconds, with the broker mount's hourly job finishing anything the delete slots could not take. |
| `juicefs.volume.compression` | `juicefs-volume`, `format-volume` | `lz4` | Block compression of a new filesystem, one of `lz4`, `zstd`, or `none`. |
| `juicefs.volume.background_jobs` | `juicefs-volume` | `true` | Whether this mount runs the background jobs. |
| `juicefs.driver.background_jobs` | `juicefs-volume-driver` | `false` | Whether the cell's per-volume mounts run the background jobs. `false` passes `--no-bgjob`. |

### How the settings reach a filesystem

The `juicefs-volume` job applies the trash and compression settings on the bootstrap instance when `juicefs.volume.initialize` is `true`, before it mounts. The `format-volume` errand applies the same settings. The launcher runs two commands, and both are safe to repeat on every start.

1. `juicefs format --no-update --trash-days N --compress C` creates a filesystem that does not exist yet, with both settings. On an existing filesystem it does nothing.

2. `juicefs config --trash-days N --yes` brings an existing filesystem's trash retention to `N`. When the value already matches, it prints `Nothing changed.` and exits. The `--yes` flag answers the confirmation that JuiceFS asks for when trash is turned off, because the launcher has no terminal.

Running clients reload the filesystem settings on their heartbeat, so the cell mounts pick up a new trash retention without a restart.

Compression works differently. JuiceFS does not record the algorithm per block, and `juicefs config` has no compression flag. `juicefs format` refuses to change it on an existing filesystem unless it runs with `--force`, and forcing it would make existing blocks unreadable. So an existing filesystem keeps the compression it was formatted with, and `juicefs.volume.compression` only affects filesystems that the release creates.

After a successful format, the launcher reads the stored settings with `juicefs config` and compares the compression. When the property differs from the filesystem's, it writes one line to `/var/vcap/sys/log/juicefs-volume/initialize.stderr.log` that names both values and says the filesystem keeps its own. A filesystem that stores no compression counts as `none`. If the launcher cannot read the settings, it logs that it could not compare and carries on, because the check is advisory.

The launcher applies `trash_days` on every start of the bootstrap instance. A manual `juicefs config --trash-days` change, such as one made during an incident, therefore reverts at the next restart of the mount. To keep a different value, change the `juicefs.volume.trash_days` property and deploy.

The launcher retries the format and config pair up to 60 times at 5-second intervals, then it exits and Monit starts it again. A lasting backend fault in either command therefore keeps the broker's mount down, and the broker with it, until the fault clears. To bring the mount up while a backend fault persists, set `juicefs.volume.initialize: false`. That skips both commands, so the mount starts against the filesystem as it is, and the trash retention stays at whatever the filesystem holds.

### What turning trash off changes

With `trash_days: 0`, a removed file is deleted once no client holds it open, and the slices that overwrites and compaction replace are freed instead of waiting a day. The mount's delete workers usually finish this within seconds. They take only a limited number of files at a time, so when a burst of deletes fills every slot, the broker mount's hourly job finishes the rest, and that can take up to about two hours. On the first background run after the change, the broker mount also empties what the old retention left behind. That covers trash entries more than two hours old and every delayed slice. Removed files can no longer be recovered from `/.trash`, so restore lost data from backups.

## Deprovisioning

When Cloud Controller deletes a service instance, the broker removes two things, and neither one goes to trash.

- The instance directory, `/cf-volumes/<guid>`, which it removes with `juicefs rmr --skip-trash`. Its directory quota goes with it.

- Its own record, `/.juicefs-broker/instances/<guid>.json`, which it removes the same way.

The broker checks that each path is gone before it moves on. If either one is still there, the request fails and Cloud Controller retries it.

The broker's mount deletes the removed objects in the background, and its delete workers usually free them within seconds. When all of the delete slots are busy, which can happen when an instance holds a very large number of files, the broker mount's hourly job finishes the work, and that can take up to about two hours. Deprovisioning therefore does not run `juicefs gc`. A gc run lists every object in the shared bucket, so its duration grows with the whole filesystem rather than with the instance. It would compete with every other instance for the object store, and it could outlast Cloud Controller's broker request timeout. With trash off, the broker mount's background jobs already handle what a gc run would add for one instance. Keep gc for the manual cleanup described below.

Files that an app removed while trash was still on, and slices that compaction replaced in that period, are no longer part of the instance directory, so deprovisioning cannot find them. They expire with the rest of the trash. The same goes for the broker's first, pending record of an instance, which provisioning replaces with a rename once the instance is ready. With trash on, JuiceFS keeps the replaced copy, a few hundred bytes, in trash.

## Who runs the background jobs

The `juicefs-volume` mount on the `juicefs-broker` VM is the only owner. It mounts the whole filesystem for the life of the VM, and the broker depends on it already, so the jobs always have a home while the service is up, and their logs stay in one place, under `/var/vcap/sys/log/juicefs-volume/`.

The cell's per-volume mounts run with `--no-bgjob`. They exist only while a bound app runs, and an hourly cleanup started on a cell would delete objects with the cell's CPU and network and stop partway when the app stops. JuiceFS coordinates the jobs between clients, so leaving them on in more places causes no damage, but it moves that work onto the cells. If you deploy without a `juicefs-volume` mount, set `juicefs.driver.background_jobs: true` so that something still runs them.

## Checking trash and reclaiming space

Run these commands as root on the `juicefs-broker` VM. The `juicefs` CLI needs the metadata URL, and it reads the metadata password, the object store credentials, and the CA bundle from the environment, as `/var/vcap/packages/juicefs-launcher/bin/juicefs-launcher` passes them to each run. The rendered configuration at `/var/vcap/jobs/juicefs-volume/config/config.json` holds the values. Set `META_PASSWORD`, `ACCESS_KEY`, `SECRET_KEY`, and `SSL_CERT_FILE` from it in your shell, rather than on a command line, and build the metadata URL the way the launcher does, without the password in it.

```sh
bosh -d <deployment> ssh juicefs-broker/0
sudo -i
juicefs=/var/vcap/packages/juicefs/bin/juicefs
meta=<metadata URL without the password>
```

This shows the filesystem settings, including `TrashDays` and `Compression`, with secrets masked.

```sh
$juicefs config "$meta"
```

This counts trash files, trash slices, and pending deletes. JuiceFS prints the counts as JSON under `Stat`, in the fields `TrashFileCount`, `TrashFileSize`, `TrashSliceCount`, `TrashSliceSize`, `PendingDeletedFileCount`, `PendingDeletedFileSize`, `PendingDeletedSliceCount`, and `PendingDeletedSliceSize`, with sizes in bytes. It leaves out any field whose value is zero, so a filesystem with nothing waiting shows none of them.

```sh
$juicefs status --more "$meta"
```

This lists the trash directories, which are named by the UTC hour of deletion.

```sh
ls /var/vcap/data/juicefs-volume/mount/.trash/
```

This checks how much the object store holds beyond what the metadata references, and it changes nothing.

```sh
$juicefs gc "$meta"
```

Adding `--delete` frees leaked objects, expired trash, delayed slices, and pending deletes.

```sh
$juicefs gc --delete --threads 10 "$meta"
```

Keep `--threads` at 10, the JuiceFS default, because higher counts can exhaust DNS lookups against the object store. A gc run lists the whole bucket, so start it in a `tmux` or `screen` session and expect it to take a while on a large filesystem. It honors the current `TrashDays`, so with trash at `0` it empties all of the trash. It leaves objects written in the last hour alone, so a run straight after a large delete may report them as skipped.

After a large delete, an object store on a thin pool may also need a trim on its host before the pool shows the space as free.
