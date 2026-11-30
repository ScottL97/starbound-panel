# afkbot — headless Starbound client

`sbbot.py` / `sbproto.py` are vendored from the `starbound-mods-zh` workspace. They
implement just enough of the Starbound binary protocol to log in as a normal
client, warp into a chosen world and stay there, which is what keeps that world
loaded while no human is in it.

The panel runs them as child processes (see `internal/supervisor/bots.go`), so a
bot dies with the panel pod — intentional, because the game server dies with the
same pod and every world unloads anyway.

Targets come from the environment:

| Variable | Meaning |
|---|---|
| `SB_HOST` / `SB_PORT` | game server address (the panel passes `127.0.0.1:<SB_GAME_PORT>`) |
| `SB_NAME` | in-game name, shown in the player list |
| `SB_ACCOUNT` / `SB_PASSWORD` | server account; must be an admin in `serverUsers` to warp into someone else's ship |
| `SB_TARGET_WORLD` | `CelestialWorld:x:y:z:planet[:sat]`, bare `x:y:z:planet`, or `ClientShipWorld:<uuid>` |
| `SB_UUID_FILE` | keeps the client identity stable across restarts |

Notes:

- Warping into a **ship** world only works while that ship's owner is online: the
  server cannot load a ship world without its owner's client.
- Warping into a **celestial** world always works; the server creates/loads it on
  demand.
- Keep `SB_HB=step+ping` (the default): the server kicks clients that stop
  sending `StepUpdate`.

To refresh these files, copy them back from the mods workspace and rebuild the
image.
