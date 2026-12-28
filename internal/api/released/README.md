# Released API schemas

One `vX.Y.Z.json` per released version: that release's `openrpc.json`.
`TestReleasedSchemas` compares the current schema with each of them.

The release workflow adds them (`.github/scripts/store-api-schema.sh`, on the
release PR). Never edit or delete one to make the test pass: it stands for
clients that are already installed.
