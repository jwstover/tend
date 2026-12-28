# Released transcript samples

One `vX.Y.Z.jsonl` per released version: that release's `../sample.jsonl`, a
saved transcript with every kind and field it wrote. `TestOlderTranscriptsOpen`
checks that each still opens with nothing lost.

The release workflow adds them (`.github/scripts/store-api-schema.sh`, on the
release PR). Never edit or delete one to make the test pass: it stands for
transcripts already on people's machines.
