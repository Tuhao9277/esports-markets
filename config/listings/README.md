# Startup listings

JSON files here (`*.json`) are applied with `SessionControl.List` when the
exchange boots. Listing is idempotent: a symbol already in the DB with the
same supply and IPO price is left alone.

Shape matches `POST /internal/v1/listings` (see `examples/listing-bin.json`
and `contracts/internal-api.yaml`). `basis` and other extra fields are
ignored.

BIN ships by default as `bin.json` so a fresh `npm run dev` / exchange boot
has a tradable symbol without a manual curl.
