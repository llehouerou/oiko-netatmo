# oiko-netatmo

Netatmo weather stations for [Oiko](https://github.com/llehouerou/oiko): the `netatmo` type
of Bridge, added to an Oiko build like any other. It polls Netatmo's cloud API
(`getstationsdata`) every 5 minutes
([ADR 0012](https://github.com/llehouerou/oiko/blob/main/docs/adr/0012-netatmo-weather-through-its-cloud-api.md)):
the stations upload their measures to Netatmo every 10 minutes and have no local API, so while
the internet or Netatmo is down the Bridge is offline.

It is one of the two reference types that Oiko's guide,
[Write a type of Bridge](https://github.com/llehouerou/oiko/blob/main/docs/write-a-bridge.md),
links: a cloud API polled, with an OAuth token kept with `bridge/store`.

What it follows, for each module of each station, the main one included:

- its measures, each a Function of the same name: `temperature` (°C), `humidity` (%),
  `co2` (ppm), `noise` (dB), `pressure` (hPa), and `rain` (mm: the last measure, the last
  hour's and today's), as the module measures them;
- its battery, a diagnostic Capability in %, for every module but the main one, which is
  plugged in;
- whether it is reachable (its Availability). An unreachable module reports nothing until
  it is back.

Nothing can be commanded. No wind gauge yet.

## Set up the Netatmo app

Oiko logs in as an app of your own, created once on Netatmo's developer site:

1. On [dev.netatmo.com](https://dev.netatmo.com), sign in with the Netatmo account of the
   stations, and create an app under *My apps*. Note its client ID, and write its client
   secret to a file only Oiko can read.
2. On the app's page, use the token generator with the `read_station` scope, and copy the
   refresh token it shows.
3. Write it to `token.json` in the Bridge's data directory, `<data>/<its name>/`:
   `/var/lib/oiko/netatmo/token.json` for a Bridge named `netatmo` on NixOS:

   ```json
   {"refresh_token": "…"}
   ```

Netatmo invalidates a refresh token once it has issued the next, so the Bridge rewrites
`token.json` on every refresh, before using the new one. A token file therefore belongs to
one Oiko instance: a second instance gets its own from the token generator. If the file is
lost or the token revoked, generate a new one the same way.

## Configure

The Bridge's section of Oiko's
[configuration](https://github.com/llehouerou/oiko/blob/main/docs/configure.md#bridges),
under `bridges`:

```json
{"bridges": {"netatmo": {
  "clientId": "0123456789abcdef01234567",
  "clientSecretFile": "/path/to/netatmo-client-secret"
}}}
```

- `clientId`: the app's client ID, required.
- `clientSecretFile`: a file holding the app's client secret, required, so that the secret
  stays out of the configuration.

Any other key stops Oiko from starting.

## Add it to Oiko

Build an Oiko with this type (Go 1.27 needed):

```sh
go run github.com/llehouerou/oiko/cmd/oiko-build@latest -with github.com/llehouerou/oiko-netatmo@latest -o oiko
./oiko -version   # lists the netatmo type, with its module and version
```

On NixOS, override Oiko's package with this module's version, and pass the secret through
`services.oiko.credentials`, which the service reads as
`/run/credentials/oiko.service/<name>`:

```nix
services.oiko.package = oiko.packages.${system}.default.override {
  bridges."github.com/llehouerou/oiko-netatmo" = "<version>"; # its latest tag
  vendorHash = "sha256-…"; # the first nix build prints it
};
services.oiko.credentials = {
  netatmo_client_secret = "/run/secrets/netatmo-client-secret";
};
services.oiko.settings.bridges.netatmo = {
  clientId = "0123456789abcdef01234567";
  clientSecretFile = "/run/credentials/oiko.service/netatmo_client_secret";
};
```

Its entry in the [catalogue](https://llehouerou.github.io/oiko-catalogue/#netatmo) gives both,
with the latest versions. Oiko's [Install](https://github.com/llehouerou/oiko/blob/main/docs/install.md)
and [Configure](https://github.com/llehouerou/oiko/blob/main/docs/configure.md#add-a-type-of-bridge)
pages say more of building and deploying it.

## Versions

Versions follow Oiko's
([ADR 0019](https://github.com/llehouerou/oiko/blob/main/docs/adr/0019-release-and-compatibility-policy.md)):
during v0, a patch release neither breaks nor adds anything, and a minor release may break
the configuration, its notes listing what changed. Each version's `go.mod` names the
minimum Oiko it needs. `token.json` is kept in format 1 with Oiko's `bridge/store`, and
migrated forward if its format ever changes.

## Develop

```sh
direnv allow   # or `nix develop`: Go 1.27
go test ./...
go run github.com/llehouerou/oiko/cmd/oiko-build@latest -with github.com/llehouerou/oiko-netatmo=. -o oiko
```

The tests run against a fake Netatmo in memory, with no network and no real clock.
[CONTRIBUTING.md](CONTRIBUTING.md) says how to contribute.

## License

[Apache-2.0](LICENSE).
