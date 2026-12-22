## 🔒 Renew an SSL Certificate
This command attempts to renew the SSL certificate for a given domain. This can be useful if a certificate is close to expiring and you want to force an early renewal.

### Interactive Usage
```bash
odac ssl renew
```
After running the command, you will be prompted to enter the domain name for which you want to renew the SSL certificate.

### Single-Line Usage with Prefixes
```bash
# Specify domain directly
odac ssl renew -d example.com

# Or use long form prefix
odac ssl renew --domain example.com
```

### Available Prefixes
- `-d`, `--domain`: Domain name to renew SSL certificate for

### Interactive Example
```bash
$ odac ssl renew
> Enter the domain name: example.com
```

### Single-Line Example
```bash
$ odac ssl renew -d example.com
✓ SSL certificate for domain example.com renewed successfully.
```

The command returns at once and the certificate is requested in the background, so this message does not mean that the new certificate is ready. Follow the result in the SSL log with `odac debug`.

If the domain cannot be validated yet, no request is sent to Let's Encrypt and the log shows the reason. See [How SSL Certificates Are Issued](02-how-certificates-are-issued.md) for the reasons, the waiting times and the setup behind Cloudflare.
