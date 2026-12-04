# abook-voice security model

The server runs on one PC on a home network and serves one owner's phone. This page describes what protects it, what does not, and how to set it up. The wire contract is `docs/protocol.md`.

## Threat model

| Asset | Protected by |
| --- | --- |
| Book text (copyrighted) | It is stored only in Postgres (`sentences.text`), never logged, and deleted when the phone acks the chapter, when the job is cancelled, or after 30 days. Logs carry only job ids, indexes, SHA-1s and lengths. |
| The synthesis service (CPU/GPU time) | The device token on every request, plus the rate limits and job quotas below. |
| Device tokens | Only their SHA-256 is stored. A token is shown once, at pairing or by `device add`. |

Out of scope:
- Anyone with access to the PC, the Docker volumes or Postgres. They can read everything, the text included.
- An attacker on the LAN who can read the traffic. It is cleartext `ws://` (see "TLS" below).

## Layers, from the outside in

1. **Where the port is published.** Set `PUBLISH_ADDR` in `.env` to the PC's LAN IP (the same as `HOST_LAN_IP`), so Docker publishes `7878` on the LAN interface only, not on every interface (VPNs, virtual adapters). Without it the port is published on `127.0.0.1` only (fail closed: the phone cannot connect). `./dev.sh up` warns about `0.0.0.0`.
2. **Windows Firewall.** `./dev.sh firewall`, from an elevated shell, adds one inbound rule: TCP 7878, Private profile, local subnet. On a network Windows calls Public (a café, a hotel), the port stays closed. The script lists any other rules, including Docker Desktop's own, that open the port on Public, but never changes them. Remove the rule with `./dev.sh firewall -Remove`.
3. **Private addresses only** (`internal/netguard`). A client whose address is not loopback, RFC 1918, link-local or IPv6 ULA gets 403. Docker Desktop NATs incoming connections, so the server usually sees a gateway address such as `172.17.0.1`. This check is a second line of defence, not the main guard. `server.allowPublicClients` turns it off.
4. **Rate limits per client IP** (IPv6 per `/64`). `/v1/*` and WebSocket upgrades: a burst of 20, then 1 per second (`limits.ipBurst`, `limits.ipRate`). `POST /v1/pair` is limited to 5 per minute (`limits.pairPerMinute`). Behind the NAT every client may share one address, so the bucket is effectively global and an unauthenticated host can empty it. A request with a valid device token (`Authorization: Bearer`, also on the WebSocket upgrade) is therefore served even from an empty bucket. Pairing has no token: a hostile host can delay it, but cannot pair.
5. **The device token.** It is 32 random bytes, sent in `hello` and as `Authorization: Bearer`. It is looked up by its SHA-256 and compared in constant time. The first WebSocket message must be a valid `hello` within 5 s, and it may be at most 4 KiB.
6. **Per-device limits.** At most 4 connections in total, one per device (a new one replaces the old). At most 4 open or queued jobs (`limits.maxActiveJobs`), checked in the same transaction as the insert, so racing connections cannot exceed it. At most 30 new jobs per hour (`limits.maxJobsPerHour`), cancelled ones included. Per job: 30,000 sentences of at most 400 UTF-16 units, 16 MiB per message.
7. **Job ids are random UUIDs.** An id that belongs to another device answers `not_found`, which reveals nothing because the id cannot be guessed.

## Pairing

```
./dev.sh pair            # needs HOST_LAN_IP in .env, or pass -host <LAN IP>
```

This shows a 6-digit code and a QR code of `abook://voice-server?host=…&port=…&code=…`. The phone exchanges the code once through `POST /v1/pair` for its token.

- The code is stored only as a hash. It expires after **5 minutes** and works **once**. Running `pair` again replaces it. Ctrl-C cancels it.
- After **5 wrong codes in total**, from anyone, the code is burned. A LAN attacker therefore gets 5 guesses in a million per code you show. Burning the code is a denial of service at worst: run `pair` again.
- The token goes into the phone's private storage, never into a backup (ABook M13).
- The device name is printed in your terminal, so control characters and bidi overrides are refused.

`abook-voice device add <name>` still prints a token directly, for development and the CLI client. Pass that token to the client with `-token-file` or `ABV_TOKEN`, not `-token`, which shows in `ps`.

## Revocation

```
./dev.sh device list
./dev.sh device remove <id>
```

Removing a device deletes it with its jobs, so its token stops working at once. Its open WebSocket is closed with `error{revoked}`:
- within a fraction of a second, through a Postgres `NOTIFY abv_devices` that every server process listens to (if that listener cannot connect at start-up, it keeps retrying, and the sweep covers the gap);
- at the latest after `server.sweepEvery` (5 s), if a server missed the notification.

## TLS

It is not implemented yet: the default is `ws://` on the LAN. ABook allows cleartext only to private addresses (`network_security_config`). The planned design is a self-signed certificate whose fingerprint travels in the pairing QR code, so the phone pins it. It is tracked as an open item for S10.

## Checklist for a new install

1. `.env`: `HOST_LAN_IP=<LAN IP>`, `PUBLISH_ADDR=<LAN IP>` (not `0.0.0.0`).
2. Windows: the home Wi-Fi is a **Private** network, and `./dev.sh firewall` has run from an elevated shell.
3. `./dev.sh up`, then `./dev.sh pair`, then scan the code with the phone.
4. `./dev.sh device list` shows the phone. Remove devices you no longer use.
