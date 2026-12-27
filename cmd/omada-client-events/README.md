# omada-client-events

Copies wireless client events (connects, disconnects and roams between access points) from an Omada controller to an HTTP endpoint, such as Vector's `http_server` source, as newline-delimited JSON. The controller doesn't offer these events through syslog.

```json
{"time":"2026-12-27T11:55:00Z","event":"roam","message":"phone: Roaming from [ap:wap-attic] to [ap:wap-tvroom]","attrs":{"client_mac":"aa:aa:aa:aa:aa:01","client_name":"phone","old_ap":"wap-attic","ap":"wap-tvroom"}}
```

It polls once a minute and needs Omada controller 6.x. Events are sent once each, and it picks up where it left off after a restart. A crash at the wrong moment can repeat a few events.

## Setup

1. In the controller's Global View, go to Settings > Platform Integration > Open API and add an app in Client mode with the Viewer role.
2. Save its ID and secret, readable only by root, in `/etc/omada-client-events.json`:

   ```json
   {"client_id": "...", "client_secret": "..."}
   ```
3. Put the options in `/etc/default/omada-client-events`. `-insecure` accepts the controller's self-signed certificate.

   ```
   ARGS=-controller https://omada.example.com:8043 -insecure -sink http://127.0.0.1:8687/
   ```
4. Install the binary in `/usr/local/bin` and `omada-client-events.service` in `/etc/systemd/system`.

Run it with `-help` for the other options.
