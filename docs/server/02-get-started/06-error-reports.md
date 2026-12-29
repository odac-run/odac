## 🩺 Error Reports

When something in ODAC itself fails, ODAC can tell its developers, so the error gets fixed without you having to write it up. **Error reports are off until you turn them on.**

```bash
odac report on
```

You can also turn them on in ODAC Cloud: open **Servers**, click the server, then **Settings**, and choose **On** next to **Error reports**.

The installer and `odac auth` ask as well, until you have answered once. Pressing Enter means no, and nobody is asked where there is no terminal, for example in a script. Reports go to ODAC Cloud, so a server that is not linked sends none.

### What Is Reported

| Kind | When |
| --- | --- |
| `crash` | A part of ODAC (the server, proxy, DNS, mail or backup) crashed or recovered from an internal error |
| `exit` | A part of ODAC died without saying why, for example because the server ran out of memory |
| `install` | A new app could not be downloaded, built or started |
| `update` | ODAC could not update itself, or went back to the previous version |

A mistake in what you typed, such as a wrong image name or an invalid URL, is not reported. A crash of your own app is not reported either.

### What a Report Holds

- The kind of error, from a fixed list, such as `out_of_memory`, `git_clone` or `disk_space`
- The place in ODAC's code: function, file name and line
- The exit code or signal, if there is one
- How often it happened, and when it did first and last
- The ODAC version, the operating system and its version, and the CPU architecture

For example:

```json
{
  "kind": "install",
  "component": "server",
  "type": "git_clone",
  "stack": [
    {
      "func": "odac/internal/appmgr.(*Manager).createBuilt",
      "file": "built.go",
      "line": 214
    }
  ],
  "count": 1,
  "first": 1772323200000,
  "last": 1772323200000,
  "version": "2.5.2",
  "os": "linux",
  "os_version": "ubuntu 24.04",
  "arch": "arm64"
}
```

### What Is Never Sent

- Error messages and log lines
- App, image, repository and domain names
- File contents and paths on your server
- Environment variables, passwords and keys
- Anything about your visitors or your mail

A report has no field any of these could be written to. It travels over the connection your server already has to ODAC Cloud, so ODAC Cloud knows which server sent it.

### See What Is Sent

```bash
odac report show
```

ODAC Cloud shows the same list in the server's settings under **See what was sent**. The command prints the reports that wait and the last 20 that were sent, exactly as they leave the server. The same error is counted in one report instead of being sent again and again. ODAC sends a new batch at most once an hour and no more than 100 reports a day.

### If the Installation Stops Halfway

If you said yes in the installer and the installation then fails, the installer sends the step it stopped at, the exit code, the name of the operating system and the CPU architecture. This is counted and not linked to you or your server.

### Turn It Off

```bash
odac report off
```

Reports that wait are deleted. Reports ODAC Cloud already has are deleted after 90 days, or as soon as you remove the server from ODAC Cloud. While reports are off, ODAC sends nothing and deletes the traces of a crash without reading them.

To keep reports off whatever is chosen with the command or in ODAC Cloud, set the environment variable `ODAC_REPORTS=off` on the ODAC container.
