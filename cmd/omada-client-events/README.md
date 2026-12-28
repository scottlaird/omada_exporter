# omada-client-events

Copies wireless client events (connects, disconnects and roams between access points) from an Omada controller to an HTTP endpoint, such as Vector's `http_server` source, as newline-delimited JSON. The controller doesn't offer these events through syslog.

```json
{"time":"2026-12-27T11:55:00Z","event":"roam","message":"phone: roamed from wap-attic to wap-tvroom (home)","attrs":{"client_mac":"aa:aa:aa:aa:aa:01","client_name":"phone","ssid":"home","old_ap":"wap-attic","ap":"wap-tvroom"}}
```

It polls once a minute, and works the events out from the controller's lists of finished sessions and online clients. Client history has to be enabled in the controller. Tested with controller 6.3.

- Connects and disconnects carry the controller's own times. A disconnect also has the session's start, length and traffic.
- A roam is an online client whose access point changed during a session. Its time can be a minute late, and only the last of several roams between two polls is seen. A client that starts a new session on another access point shows up as a disconnect and a connect.
- Events carry the client's band, channel, signal strength (`rssi_dbm`) and signal-to-noise ratio (`snr_db`) where they're known. On a disconnect, they're the last values seen while the client was online. A roam also has the values from the old access point, such as `old_rssi_dbm`. The controller refreshes these only every few minutes, so they can be out of date. Sessions too short to be seen online don't have them.
- Events don't say why a client disconnected.
- Events are sent once each, and it picks up where it left off after a restart. A crash at the wrong moment can repeat a few.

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
