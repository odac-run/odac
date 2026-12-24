# DNS nameservers: invariants

Scoped rules for the nameserver setting in `internal/dataplane/nameservers.go`, loaded when an agent works in this subtree. The project-wide rules are in the root `AGENTS.md`. Each rule records a bug or a design decision; keep its reason when you edit it.

- **The setting is `config.dns[zone].ns`** (`dnsconfig.Nameservers`), and odac-dns answers from it. A zone without it is served as `ns1`/`ns2` with the dynamic addresses, so a config from an older version keeps working.
- **An automatic address never moves by itself.** `settleAuto` replaces it only when it left the server, and only within its address family. The registrar holds glue for it: following a PTR record that appears later would break a working zone, and one failed external IPv4 lookup makes the server look IPv6-only. A zone from before the setting starts with the address it was served with (`AddressFor`), not with the default of a new zone.
- **A new default prefers IPv4** (PTR of the host, PTR in the zone, first public one). IPv6 is chosen only without a public IPv4, because many registrars refuse IPv6 nameservers.
- **A renamed host keeps answering** (`Retired`, bounded). The registrar delegates to the old name until its owner changes it there, and NXDOMAIN for that name takes the zone down.
- **Operator records win over the setting.** NS records at the apex replace it (`editable: false`, `SetNameservers` refuses). An A or AAAA record on a host decides its address; choosing an address rewrites that record, and a request without `ip` for a host leaves it alone. A new name must be free of A, AAAA and CNAME, or a later address change would rewrite an app's record.
- **`dns.ns.*` is Hub only.** The setting covers every zone on the server, so if it is ever registered on the local API it belongs in `appDeniedActions`.
