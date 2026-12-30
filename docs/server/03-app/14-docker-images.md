## 🐳 Docker Images

Any public Docker image can be installed as an app, including ones that are not in the ODAC catalog.

```bash
odac app create --image nginx
odac app create --image ghcr.io/org/app:1.2 --name my-app
```

The image can be given as a name, as a `docker pull` line, or as the address of its page on Docker Hub, Quay or GitHub Packages. Without a tag, `latest` is used.

### Supported Registries

- Docker Hub (`docker.io`)
- GitHub Container Registry (`ghcr.io`)
- Quay (`quay.io`)

Only public images can be installed. Other registries, private images and images pinned by digest (`@sha256:`) are refused.

### What Is Detected

- **Port**: once the app answers HTTP on a port, ODAC routes its domains to that port. A port the image declares (`EXPOSE`) is only a hint and is passed to the app as `PORT`. No port is opened on the server by itself.
- **Volumes**: the paths the image declares (`VOLUME`) are kept in the app's directory, at most 16 of them. Files the image ships there are copied in first. System paths, paths inside another volume and unusual path names are left out, and the build log says so.

An image that declares neither still installs. Add ports and volumes to the app afterwards. **Data written outside a volume is lost when the container is recreated**, so check the image's documentation for where it keeps its data.

Environment variables the image needs are not detected. An app that stops right after it starts usually misses one: its log names it.

### When an Install Is Refused

| Reason | Meaning |
|---|---|
| `invalid_image` | The text is not an image name, or its registry is not supported. |
| `not_found` | The image or tag does not exist, or it is private. Registries do not say which. |
| `registry` | The registry could not be reached or refused the request. |
| `rate_limited` | The registry's pull limit is reached. |
| `platform` | The image has no version for the server's CPU architecture. |
| `too_large` | The image's metadata is larger than 1 MB. |
| `disk` | The disk does not have enough free space. |
| `timeout` | The download made no progress for 15 minutes, or took longer than 6 hours. |
| `start` | The image is fine, but its container did not start. |

A refused install leaves no app behind.

### Before You Install

- **ODAC does not review these images.** An image runs its author's code on your server. Install images from publishers you trust.
- **They are not updated by ODAC.** There is no version tracking for them, and a restart keeps the image that is on the server.
- **On a server linked to ODAC Cloud**, the name and tag of an image that was installed successfully are counted, to decide which apps the catalog should add. Environment variables and app data are not part of it.
