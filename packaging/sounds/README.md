# Sound sync (`echopbx-sounds`)

Uploaded prompts and hold music are stored in the EchoPBX database. This program runs on the Asterisk machine,
fetches them from the gateway and writes them where Asterisk reads them. Without it, uploads stay on
**Waiting for Asterisk** and calls cannot play them. The console warns on the Sounds page while it is not connected.

It only makes outgoing HTTPS requests to the gateway.

## Before you start

- The gateway has migration `db/migrations/020_sounds.sql` applied and runs with `ECHOPBX_SYNC_TOKEN`
  (`openssl rand -hex 32`). It serves `/v1/sync/` only when the token is set.
- Whatever publishes the gateway routes `/v1/sync/` to it and accepts request bodies of 25 MB.
- Asterisk's data directory is `/var/lib/asterisk` (`asterisk -rx 'core show settings'`). The paths are fixed,
  so stop if it differs.
- Realtime `ps_endpoints` has the `moh_suggest` column, which phone hold music uses.
- Asterisk's ARI user is not read-only: the gateway reloads music on hold through it.

## Install

1. Build, on a computer with Go (`AGENT_ARCH=arm64` for an ARM machine):

   ```sh
   make sounds-agent AGENT_ARCH=amd64
   ```

2. Copy `build/bin/echopbx-sounds`, `install.sh` and `echopbx-sounds.service` into one folder on the Asterisk
   machine.
3. From that folder:

   ```sh
   sudo sh install.sh ./echopbx-sounds
   ```

4. Set both values in `/etc/echopbx/sounds.env`. The address is the one the console is served from, with no path.
   It must be `https://`.

   ```sh
   ECHOPBX_URL=https://pbx.example.com
   ECHOPBX_SYNC_TOKEN=<the gateway's token>
   ```

5. Start it:

   ```sh
   sudo systemctl restart echopbx-sounds
   ```

The installer adds the program to `/usr/local/bin`, a systemd unit that runs as `asterisk`, the folders
`/var/lib/asterisk/sounds/echopbx` and `/var/lib/asterisk/echopbx`, and one `#include` line in
`/etc/asterisk/musiconhold.conf`. The first run keeps a copy of that file as `musiconhold.conf.bak-echopbx`.

## Check

- The warning on the Sounds page goes away within a minute, and uploads turn **Ready**.
- Create a hold music collection and add a track. `asterisk -rx 'moh show classes'` lists an `echopbx-t...-m...`
  class without a manual reload.
- Make test calls: a prompt in a call flow, a queue using the collection, and a call held from a phone.

## Problems

```sh
sudo systemctl status echopbx-sounds
sudo journalctl -u echopbx-sounds -n 30
```

- `set ECHOPBX_URL and ECHOPBX_SYNC_TOKEN`: `sounds.env` is empty or the address is not `https://`.
- A 401 or 404 answer: the tokens differ, the gateway has no token, or `/v1/sync/` does not reach it.

## Upgrade

Build again, copy the three files and run `install.sh` again.

## Remove

1. In the console, set queues and phone hold music back to the default, and remove library sounds from call flows.
2. `sudo systemctl disable --now echopbx-sounds`
3. Delete only the `#include /var/lib/asterisk/echopbx/musiconhold.conf` line from `musiconhold.conf`, then
   `sudo asterisk -rx 'moh reload'`. Do not copy the backup over the file: that drops every later change.
