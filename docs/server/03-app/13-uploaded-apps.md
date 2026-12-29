## 📦 Uploaded Apps

An app can be deployed from an archive instead of a git repository. The file travels from the browser through the ODAC Cloud edge straight to your server: the edge passes it on without storing it, and your server only makes an outbound connection, so it needs no open port for this.

ODAC then builds the archive the same way it builds a repository: with your `Dockerfile` if there is one, otherwise by detecting the language from its project files.

### What the Archive May Hold

- **Format**: `zip` or `tar.gz`.
- **Root**: if everything is inside one folder, that folder is the project.
- **Left out**: `.git`, `__MACOSX`, `.DS_Store`, and a `node_modules` folder next to a `package.json`, which the build installs again.
- **`.env` files are left out too**, because their values would end up readable in the image. Set them as the app's environment variables. Samples such as `.env.example` are kept.
- **Refused**: paths and links that point outside the project, hard links, devices, password protected zips, and archives that unpack to more than 8 GB or 200,000 files, or to more than the disk can take.

### Where It Is Kept

The archive of the running version stays in the app's directory under `.source`, so the app can be rebuilt without sending the file again. A new version replaces it once it is live. Files the new version no longer has are gone; volumes and environment variables stay.

If the build fails, the old version keeps running. If the new version is built but its container cannot start, the app returns to the old one.

The images of the last three builds are kept for an instant rollback. After one, the app runs an earlier build whose archive is no longer kept. It restarts normally, but rebuilding it needs a new upload.

An uploaded file that is never deployed is removed after an hour.

### Using Another Edge

`ODAC_EDGE_URL` in the ODAC server's environment replaces the default edge, `https://tunnel.odac.run`. It is meant for servers linked to a development Cloud and takes an `https` address without a path. With an invalid value the server refuses uploads and says so in its log.
