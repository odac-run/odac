## 🌡️ Hardware Health

On a physical server, ODAC reads the temperature of the hardware and what the disks say about their own condition. A server linked to ODAC Cloud sends these readings there, so you can be warned before a disk fails.

### What Is Read

| Reading | How often | Source |
| --- | --- | --- |
| Temperature of the CPU, disks and GPUs | With the server's live usage figures | The host's own sensors |
| Disk health | Once an hour | The disk's SMART data, read with `smartctl` |

For each disk, ODAC reports whether the disk itself says it is failing, how many sectors it replaced or cannot read, and how much of its rated write life is used. A value the disk does not provide is left out.

- `smartctl` is part of the ODAC image. There is nothing to install or configure on the host.
- Reading is all ODAC does: it never starts a disk self-test and changes no disk setting.
- A sleeping disk is not woken up. It is read the next time it is awake.
- The disk's serial number is not sent. ODAC sends a short fingerprint instead, to tell a replaced disk from the old one.

### When Nothing Is Reported

- **Virtual servers.** Their disks belong to the provider's hardware, and what a virtual machine sees of them says nothing about their condition. Disk health is read only when ODAC can tell that the server is physical.
- **Disks behind a hardware RAID controller.** ODAC sees the volume the controller presents, not the disks in it. Use the controller's own tools to watch them.
- **Some USB enclosures**, which do not pass SMART data through.

> [!NOTE]
> A disk can fail without any warning. Disk health does not replace a [backup](../08-backup/01-overview.md) on another disk or server.
