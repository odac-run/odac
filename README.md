<p align="center">
  <img src="https://odac.run/assets/img/github/odac/header.png?v=3" alt="ODAC Header">
</p>

# ⚡ ODAC



**ODAC** is a high-performance, autonomous server deployment system designed to simplify DevOps. It provides a robust, self-managing infrastructure for hosting and managing modern web applications with enterprise-grade stability.

## ✨ Key Features

*   🛠️ **Zero-Bloat Architecture:** Engineered for maximum efficiency, leaving almost all system resources for your applications. No external dependencies like Redis, Postgres, Nginx, or Traefik required. Just download and run.
*   ⚡ **Next-Gen Performance:** Built-in Go Proxy automatically upgrades legacy apps (Node.js, PHP, Python) to HTTP/3 (QUIC) and 0-RTT. Adaptive Smart Cache keeps hot static assets in memory and serves 103 Early Hints before your app even responds. Get instant page loads without changing a single line of code.
*   🚀 **Zero-Config Deployment:** Push your code, and ODAC handles the build, ports, and reverse proxying automatically.
*   🔄 **Zero-Downtime Infrastructure:** ODAC updates itself with zero downtime and automatic rollbacks. For your apps, it uses true Blue-Green deployments with TCP Readiness Probes: traffic switches atomically, and only once your new container is booted and listening. Until then, the old one keeps serving.
*   🐳 **Secure Isolation:** Applications run in isolated lightweight containers, preventing "noisy neighbor" issues.
*   🔒 **Autopilot Security:** Zero-touch SSL generation, auto-renewal, and strict traffic analysis (Replay Attack protection).
*   📬 **Built-in Mail Server:** A production-ready SMTP/IMAP server included. No need for external email services.
*   💾 **Built-in Backups & Snapshots:** Encrypted, deduplicated backups to S3, SMB/NFS, WebDAV or another disk, on your schedule and without stopping your apps. Databases are captured through their native dump tools for consistent restores, and automatic snapshots before every deploy, app deletion and ODAC update give you an instant way back.
*   📊 **Cookieless HTTP Analytics:** Zero-script traffic analytics captured directly at the proxy for ODAC Cloud, with no cookies and no changes to your apps. Tracks pageviews (including soft navigations), HTTP health, 404 reports, crawler activity, and live request samples using local GeoIP lookups and automatic path secret masking; raw IP addresses never leave your server.
*   🌐 **Private Cloud Tunnels:** No public IP? No problem. Securely access self-hosted apps behind NAT or firewalls through ODAC Cloud, no port forwarding needed. Tunnels are private by default; only you can access your own apps.


## 🚀 Quick Start

> 🔥 **Install with a single command. Works on Linux and macOS.**

```bash
curl -sL https://get.odac.run | sudo bash
```

<p align="center">
  <img src="https://odac.run/assets/img/github/odac/terminal.gif?v=1" width="800" alt="Terminal recording: one command installs ODAC, a second one adds Redis, and the app list shows it running">
</p>

This command:

- 🐳 **Installs Docker** automatically if it's missing from your system.
- 📦 **Deploys ODAC** inside a secure, production-ready container.
- 🚀 **Initializes the System** and prepares it for immediate use.


## 💻 CLI & Usage

After installation, simply run `odac` to view the **System Dashboard**, status, and available commands:

```bash
odac
```

To deploy a new application from a Git repository, a template, or a public Docker image:

```bash
odac app create
```

## ☁️ ODAC Cloud

Connect your servers to **ODAC Cloud** for a unified dashboard experience. Manage multiple servers, view aggregated metrics, and deploy apps from a single interface.

<p align="center">
  <img src="https://odac.run/assets/img/github/odac/panel.gif?v=1" width="800" alt="ODAC Cloud demo: a GitHub repository is dragged onto a canvas full of apps, its build log streams, and the app goes live with its domain, CPU and RAM">
</p>

Sign in at [app.odac.run](https://app.odac.run), create a project, and run the install command it shows on your server to connect it.

*   **Remote Management:** Control your servers from anywhere.
*   **Real-Time Metrics:** Visualize detailed performance data.
*   **HTTP Analytics:** Privacy-first, cookieless analytics measured at the proxy with non-blocking capture. Explore pageviews, response time histograms, status code health, 404s, bot breakdowns, and live traffic maps in the dashboard, backed by per-domain toggles, local GeoIP resolution, and resilient local spooling across updates or disconnects.
*   **Multi-Server Aggregation:** Manage your entire fleet in one place.
*   **Secure Tunnels:** No public IP? No problem. Access self-hosted apps behind NAT, firewalls, or private networks through ODAC Cloud without port forwarding. Tunnels are private by default: only you can access your own apps. ODAC maintains a persistent, multiplexed connection to the cloud and relays traffic directly to your local apps with minimal latency.

## 📚 Documentation

For more detailed information and API reference, please check out our [official documentation website](https://odac.run/docs).

## 📄 License

This project is licensed under the AGPL-3.0 License. See the [LICENSE](LICENSE) file for details.
