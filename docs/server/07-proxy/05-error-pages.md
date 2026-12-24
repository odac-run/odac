# Error Pages

When a request cannot reach your app, ODAC answers in its place with an error page: the app is stopped, it does not respond, or the visitor is refused. The pages work out of the box, in light and dark mode, and each domain can have its own instead.

ODAC never touches the errors your app sends. If your app answers `404` or `500`, the visitor gets that answer unchanged.

## When ODAC Answers

| Status | Title on the page | Reason |
|---|---|---|
| `503` | This site is temporarily unavailable | The app is stopped, restarting, or accepts no connections |
| `504` | This site is taking too long to respond | The app took the request but sent nothing back for 60 seconds |
| `502` | Something went wrong on this site | The app closed the connection or sent an invalid response |
| `404` | There is no site at this address | The domain points to this server, but no app is connected to it |
| `403` | Access denied | The visitor's address is on the firewall's blacklist |
| `403` | This site needs a client certificate | The host requires a [client certificate](../06-domain/04-client-certificates.md) the visitor did not present |
| `429` | Too many requests | The visitor went over the request limit. By default that is 1000 requests a minute from one address |

- **Only page views get HTML.** A request whose `Accept` header names `text/html`, as a browser sends when it opens a page, gets the page. API calls, scripts, images and command line tools get the title as one line of plain text with the same status.
- **Nothing is cached.** Every answer carries `Cache-Control: no-store`, so visitors see your site again as soon as the app is back. `503` and `429` also carry `Retry-After`.
- **An unknown domain gets its page over plain HTTP only.** ODAC has no certificate for a domain it does not know, so over HTTPS the browser shows its own connection error. Requests without an HTML `Accept` header are disconnected.

## Use Your Own Page

Write one HTML file and give it to the domain:

```bash
odac domain error-page set -d example.com --file error.html
```

It replaces every page in the table above that belongs to a domain, whatever the reason, and applies right away. An unknown domain always gets the default page.

```html
<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{{title}}</title>
  <style>
    body { font-family: system-ui, sans-serif; max-width: 32rem; margin: 20vh auto; padding: 0 1rem; }
  </style>
</head>
<body>
  <p>Error {{status}}</p>
  <h1>{{title}}</h1>
  <p>{{message}}</p>
  <p><small>{{domain}} {{request_id}}</small></p>
</body>
</html>
```

### Placeholders

| Placeholder | Value |
|---|---|
| `{{status}}` | The status code, for example `503` |
| `{{title}}` | The title from the table above |
| `{{message}}` | One or two sentences that explain the reason, in English |
| `{{domain}}` | The host the visitor opened, for example `blog.example.com` |
| `{{request_id}}` | The ID of the request. Empty when the request was never sent to the app, for example while the app is stopped |

All of them are optional, and values are escaped for HTML. Any other text in double braces stays as it is. Use them in text, not inside a `<style>` block or an attribute without quotes.

### What the File May Contain

- **Everything must be inside the file.** Put styles in a `<style>` block and embed images and fonts as `data:` URLs. A page cannot load anything from your site or another one.
- **Scripts and forms do not work.** ODAC blocks them on error pages. Links work.
- **The file must be UTF-8 text, not empty, and at most 256 KB.** `set` refuses anything else and tells you why.

ODAC keeps its own copy, so run `set` again after you edit the file. The copy is part of a server backup and is deleted together with the domain.

### Subdomains

Subdomains use the page of their main domain, so set the page there. A subdomain connected to a different app than its main domain is a domain of its own and needs its own page.

## See or Remove Your Page

```bash
odac domain error-page show -d example.com    # Print the page in use
odac domain error-page reset -d example.com   # Go back to the default page
```

To see it as a visitor does, stop the app for a moment and open the domain in a browser.

If the saved copy is ever missing or damaged, visitors get the default page and `show` tells you what is wrong. Run `set` again to fix it.

## Good to Know

- Only the server operator can change error pages. An app cannot, whatever [API access](../03-app/08-api-access.md) it has.
- Sites opened through an ODAC tunnel always show the default page.
