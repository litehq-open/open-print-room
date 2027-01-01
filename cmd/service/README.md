# Print service

The print service from `guide/protocol.md`. It speaks HTTPS only, stores its
state as JSON files with atomic rename under `data_dir`, and keeps uploaded
PDFs in files named by random ids. Standard library only, no database.

## Settings file

Copy `config.example.json` and fill it in. Tokens are never written in the
clear: the settings file holds their SHA-256 hex hashes.

| Field | Meaning |
|---|---|
| `listen` | listen address, for example `127.0.0.1:8443` |
| `cert`, `key` | PEM certificate and key paths; HTTPS only, there is no plain HTTP |
| `data_dir` | folder for jobs, uploaded files, links, used passes and the session key |
| `public_url` | base URL shown in personal links |
| `connected_system_token_sha256` | SHA-256 hex hash of the connected-system bearer token |
| `pass_secret` | shared secret the connected system uses to sign member passes |
| `admin_password_hash` | salted PBKDF2-HMAC-SHA256 hash of the admin password |
| `session_lifetime` | member and admin session lifetime, a Go duration such as `8h` |
| `retention` | how long a job and its file live before expiry, such as `24h` |
| `sweep_interval` | how often the sweeper runs, such as `1m` |
| `print_pcs` | print PC id, its one printer id and `token_sha256` |
| `people` | person numbers only, never names or emails |
| `printers` | printer id, name, `paper` list, `color`, `duplex`, `pdf_direct` |

Make the hashes with the same program:

```sh
printf '%s' 'the-bearer-token' | go run ./cmd/service -hash-token
printf '%s' 'the-admin-password' | go run ./cmd/service -hash-password
```

The password hash format is `pbkdf2-sha256$<iterations>$<salt>$<key>`, with
the salt and key in unpadded standard base64.

## Running

```sh
go run ./cmd/service -config config.json
```

The service sweeps expired jobs once on start and then on `sweep_interval`.
Uploaded files are deleted when a job is `printed`, `failed` for good or
`expired`, and the member's "print again" makes a new job id from the kept
file of an `unknown` job.

## Tests

The tests start a real TLS server with the test-only certificate in
`testdata/`. They use temporary data folders and never touch a real printer.

```sh
go vet ./... && go test ./...
```
