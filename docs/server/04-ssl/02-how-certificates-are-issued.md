## 🔎 How SSL Certificates Are Issued
ODAC requests and renews Let's Encrypt certificates on its own. Let's Encrypt limits how often a domain may fail validation, so ODAC first checks that a validation can succeed. While it cannot, ODAC does not send the request, and it asks for the certificate by itself once the problem is fixed.

### When a Certificate Is Requested
- A domain is added and has no certificate yet.
- Two thirds of the current certificate's lifetime have passed. For a 90 day certificate that is 30 days before it expires.
- The certificate does not cover a subdomain of the domain.
- A subdomain is removed.
- You run `odac ssl renew`.

One certificate covers the domain and all of its subdomains. **The domain and every subdomain you added have to pass**: a single one that is missing from DNS holds back the whole certificate.

### The `www` and `mail` Subdomains
ODAC adds `www` and `mail` to every domain, so these two are optional:

- If the domain passes but `www` or `mail` does not, the certificate is issued without that name. The SSL log says which one and why.
- ODAC checks the missing name about every 30 minutes and requests a new certificate with it once it works. You do not have to do anything.
- A name that the current certificate already covers is not dropped right away. ODAC waits for it until 7 days before the certificate expires, then renews without it. Only a new subdomain of yours that needs a certificate ends this wait early.

Until a missing name is added, opening it over HTTPS on this server shows a certificate warning.

### The Check Before a Request
Let's Encrypt accepts either of two proofs, and ODAC tries both the way Let's Encrypt would:

| Proof | What has to work | What ODAC checks |
|---|---|---|
| HTTP-01 | Requests for the domain reach this server on port 80, directly or through a CDN | Looks the name up in public DNS and downloads a random test token through it |
| DNS-01 | The domain's nameservers point to this server | Adds a temporary `_acme-challenge` TXT record and reads it back through public DNS |

- One working proof is enough. If the nameservers point to ODAC, a closed port 80 does not matter.
- Wildcard domains (`*.example.com`) can only use DNS-01, so their nameservers must point to ODAC.
- The domain's IP address is **not** compared with the server's. A domain behind a CDN resolves to the CDN and still works.
- Only a certain failure stops a request. If the check gives no clear answer, for example because the router does not let the server reach its own public address, ODAC sends the request anyway.

### Using Cloudflare or Another CDN
Proxied (orange cloud) domains work. Set them up like this:

1. Create a DNS record at Cloudflare for the domain, and for `www` and `mail` if you use them, pointing to your server. ODAC's own DNS records are not used while the nameservers belong to Cloudflare.
2. Keep `mail` on **DNS only** (grey cloud), since Cloudflare's proxy does not carry mail traffic.
3. Set the SSL/TLS mode to **Full**. Do not use **Flexible**: ODAC redirects HTTP to HTTPS, which ends in a redirect loop.
4. Switch to **Full (strict)** once the first certificate is issued. Before that the server only has a self-signed certificate, which strict mode rejects.

**Always Use HTTPS** can stay on in **Full** mode. Firewall rules, bot challenges and login pages (such as Cloudflare Access) must let `/.well-known/acme-challenge/` through.

**Required client certificates** and a CDN that upgrades requests to HTTPS exclude HTTP-01. A domain set to `required` ([Client Certificates](../06-domain/04-client-certificates.md)) refuses every HTTPS connection without a client certificate, and Let's Encrypt, sent to HTTPS by the CDN, has none. Let the CDN leave `/.well-known/acme-challenge/` on HTTP, or point the nameservers to ODAC so that DNS-01 works. Without a CDN nothing is needed: the token is fetched over port 80.

> **Note:** mail clients that connect to `mail.example.com` need that name in the certificate. If you use ODAC's mail on this domain, make sure its DNS record exists.

### Why a Certificate Is on Hold
The reason is written to the SSL log, which you can watch with `odac debug`. It is logged once and again only when it changes:
```
SSL certificate for example.com not requested, validation cannot succeed yet. Checking again on its own. HTTP-01: example.com: it has no A or AAAA record in public DNS; DNS-01: example.com: its DNS is not served by ODAC
```
Fixing **either** the HTTP-01 or the DNS-01 part is enough.

| Reason | What to do |
|---|---|
| `it has no A or AAAA record in public DNS` | Create the record for the name shown, or remove that subdomain with `odac domain delete` |
| `... the current certificate still covers ...` | `www` or `mail` stopped working. Repair its DNS record, or remove the subdomain if you no longer need it |
| `its DNS record points to the private address ...` | Point the record to the server's public address |
| `its nameservers do not answer` | Check the nameservers set at your registrar. If they are this server, open port 53 (UDP and TCP) |
| `another server answers (HTTP ...)` | The record points to another server or a parking page, or the CDN forwards to the wrong origin |
| `it redirects where the validator does not follow` | Remove the redirect for `/.well-known/acme-challenge/`. Only ports 80 and 443 and at most 10 redirects are followed |
| `its DNS is not served by ODAC` | Normal when another company hosts your DNS. Fix the HTTP-01 part instead |
| `the proxy is not running` | Check the proxy log with `odac debug` |

### How Long ODAC Waits
| Situation | Next try |
|---|---|
| On hold, nothing was sent to Let's Encrypt | Checked again after 1, 2, 4, 8 and 16 minutes, then every 30 minutes |
| Let's Encrypt refused the validation | After 10 minutes, then 1, 3 and 6 hours, then every 12 hours |
| Let's Encrypt could not be reached | After 30 seconds, then 2 and 10 minutes, then every 30 minutes |
| Let's Encrypt reported a rate limit | When Let's Encrypt allows it again |

After a refused validation ODAC keeps checking the domain every 10 minutes. If a proof that did not work before starts working, it does not wait for the rest of the time.

Once you have fixed a problem, you can skip the wait:
```bash
odac ssl renew -d example.com
```
This checks the domain right away. It never goes beyond two failed requests per hour and never shortens a rate limit set by Let's Encrypt. If it is too early, the SSL log shows when the next request is possible.

### Settings
Set these on the ODAC container. Most servers need neither.

| Variable | Default | Description |
|---|---|---|
| `ODAC_SSL_PREFLIGHT` | on | `off` sends requests without checking the domain first. The waits after a failure still apply |
| `ODAC_SSL_RESOLVERS` | `1.1.1.1,8.8.8.8,9.9.9.9` | Public DNS resolvers the check asks, as IP addresses separated by commas. Set it if your network blocks the default ones |
