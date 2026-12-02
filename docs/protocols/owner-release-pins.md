# Owner release pins

The owner console API is mounted at `/ether/api/releases` and requires owner
authentication. Title keys are strings. Movies and individual episodes can
have a pin.

| Method and path | Body or result |
| --- | --- |
| `GET /pins` | Returns `{ pins }`, including their `fallback` mode and last check outcome. |
| `POST /pins` | Accepts `{ key, releaseId, note?, fallback? }` and returns the saved pin. |
| `POST /pins/batch` | Accepts `{ pins: [{ key, releaseId }], note?, fallback? }` and returns `{ pins }`. The mode applies to the entire batch. |
| `DELETE /pins/{key}` | Removes the pin for the title. |

`fallback` defaults to false. A strict pin stops Auto if its release cannot
play. With `fallback: true`, Auto can continue ranking in the same request.
An explicit version pick bypasses the preference. An unhealthy preferred pin's
status remains visible in the console. The `resolver.pin.unhealthy` automation
event applies to strict pins.

Resolver migration 12 adds the mode with a default of zero on SQLite and
PostgreSQL. Rows from v0.3.25 stay strict. Use the pre-upgrade database backup
when rolling back. An older binary cannot represent the preference mode.
