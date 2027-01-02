# Print service

The print service from `guide/protocol.md`. It speaks HTTPS only, stores its
state as JSON files with atomic rename under `data_dir`, and keeps uploaded
PDFs in files named by random ids. Standard library only, no database.

## Settings file

Copy `config.example.json` and replace every `REPLACE-WITH-...` placeholder.
The service refuses to start with a placeholder, with a sample value that was
once published in this repository, with a `pass_secret` shorter than 32
characters, with the same token hash used twice (connected system and a
print PC, or two print PCs), with two people having the same person number
(the error names the duplicate number), or with a `public_url` that is not
https with a host or contains a path (the error names the problem). Tokens are
never written in the clear: the settings file holds their SHA-256 hex hashes.

| Field | Meaning |
|---|---|
| `listen` | listen address, for example `127.0.0.1:8443` |
| `cert`, `key` | PEM certificate and key paths; HTTPS only, there is no plain HTTP |
| `data_dir` | folder for jobs, uploaded files, links, printer addresses, used passes and the session key |
| `public_url` | base URL shown in personal links; https with a host and no path, for example `https://prints.example` |
| `connected_system_token_sha256` | SHA-256 hex hash of the connected-system bearer token |
| `pass_secret` | shared secret the connected system uses to sign member passes, at least 32 characters |
| `admin_password_hash` | salted PBKDF2-HMAC-SHA256 hash of the admin password (600,000 rounds) |
| `session_lifetime` | member and admin session lifetime, a Go duration such as `8h` |
| `retention` | how long a job and its file live before expiry, such as `24h` |
| `sweep_interval` | how often the sweeper runs, such as `1m` |
| `stuck_after_minutes` | minutes a job may stay in `printing` without a report before it becomes `unknown`, default 30 |
| `building_time_zone` | IANA time zone name for the building, for example `Pacific/Auckland`. There is no default: empty or absent means no zone is set yet, the service still starts and runs, and page counts answer with a plain message until an admin sets the zone. Page counts use it to decide which local date a printed job belongs to. An admin can set or change it on the settings page, which stores it in `data_dir/settings.json` and takes precedence over the config file |
| `print_pcs` | print PC id, its one printer id and `token_sha256` |
| `people` | person-number strings or objects with `person` and optional `company`; never names or emails |
| `printers` | printer id, name, `paper` list, `color`, `duplex`, `pdf_direct` |

A person's `company` is read from the config file. Changing a company on the
admin page stores only that person's company in `data_dir/settings.json` as an
override; saving the time zone alone stores no companies, so later changes to
the config file still take effect. An override wins over the config file,
including an explicit empty override saved by submitting an empty company on
the admin page. There is no admin control to remove an override; to follow the
config file again, remove the person's entry from `companies` in
`settings.json` and restart the service. A settings file from an older version
that listed every company is read as overrides.

Make fresh values and hashes with the same program:

```sh
go run ./cmd/service -gen-secret
go run ./cmd/service -gen-token
printf '%s' 'the-bearer-token' | go run ./cmd/service -hash-token
printf '%s' 'the-admin-password' | go run ./cmd/service -hash-password
printf '%s' 'the-admin-password' | go run ./cmd/service -gen-hash
```

`-gen-secret` prints a fresh 32-byte `pass_secret`; `-gen-token` prints a fresh
32-byte bearer or link token; `-hash-token` prints its SHA-256 hex hash;
`-hash-password` and `-gen-hash` print a salted admin password hash. The
password hash format is `pbkdf2-sha256$<iterations>$<salt>$<key>`, with the
salt and key in unpadded standard base64, 600,000 rounds for new hashes.

## Running

```sh
go run ./cmd/service -config config.json
```

The service sweeps expired jobs once on start and then on `sweep_interval`.
Uploaded files are deleted when a job is `printed`, `failed` for good or
`expired`, and the member's "print again" makes a new job id from the kept
file of an `unknown` job. When a file is deleted its `file_id` is cleared from
the job record. A job left in `printing` for `stuck_after_minutes` becomes
`unknown`, and a late first report from the same print PC is still accepted
from `unknown` and `expired`.

The building time zone is an IANA name and has no default. The zone data is
embedded in the program with the standard library's `time/tzdata`, so it works
on Windows too. With no zone in the config file and none in
`data_dir/settings.json`, the service starts and runs: pairing, uploads, the
admin page and print PC polling all work, but no page counts are produced.
`GET /connected/v1/page-counts` answers `409` with code `conflict` and the
plain message `The building time zone is not set yet. Set the building time
zone first.` The admin page still renders, shows the same message, and shows
the time zone form with an empty value so an admin can set the zone there.

Page counts use the building time zone for local calendar dates and split
printed pages and sheets by company, printer, paper, color and sides, with
per-day and month-bounded per-week sums. Every `200` answer of
`GET /connected/v1/page-counts` carries the zone used as top-level `time_zone`
next to `people`, and the admin page shows the zone used.

A printed job's local date is fixed when it is printed, in the zone set at
that moment. Changing the building time zone afterwards applies to jobs
printed from then on and to the default current-month view, never to jobs
already printed: re-querying an earlier month after a zone change returns the
same dates and totals. Jobs printed before any zone was set get their local
date fixed once, in the first zone that is set, and never move after a later
change. An invalid or unknown time zone name is refused and the setting is not
changed; `Local` is refused too. Only an absent or empty value is allowed as
"not set yet".

The setup page asks for the building time zone first, before pairing, with
the browser's zone suggested and confirmed or changed by the person. That page
arrives with the print PC setup page (55b); until then an admin sets the zone
on the admin settings page. The setup page will call the same
`POST /admin/settings/timezone` route with the form field `time_zone`; the
route stays an admin-session form until the setup page's own caller is added.

Member sessions remember the personal link they came from. Every member
request checks that the person still exists, that the link is not withdrawn
and that each printer is still allowed; otherwise the session cookie is
cleared and access is refused. A successful upload answers `303 See Other` to
`/`, and the upload form carries a one-time `upload_id` so a reload or double
press does not make a second job. Uploads have a 5 minute limit.

All pages send `Content-Security-Policy` with `frame-ancestors 'none'` and
`Referrer-Policy: no-referrer`. Admin sign-in accepts at most 5 wrong
passwords in 15 minutes for the whole service.

Personal printer addresses are stored in `data_dir/print_addresses.json`, with
only the SHA-256 token hash. Each record keeps its person, printer, kind
(`monochrome` or `color`), name, created time, withdrawn flag and last-used
time. A new address needs a non-blank name; old records may have no name.
Several active addresses per person, printer and kind are
allowed; each address can be replaced or withdrawn on its own, at once.
Replacing keeps the name and kind and withdraws the old address. Old state
files without names or kinds load; those addresses are treated as monochrome
and shown as `Printer address`. Jobs already accepted from a withdrawn or
replaced address and their page counts stay. `GET /print/<token>` serves the
Add the printer page with the address, a Copy address button, two download
links and steps for Windows, Mac and iPhone/iPad; the `Add-Printer` command
shown for the Windows script is quoted with the same PowerShell single-quote
function as the script and then HTML-escaped; the page is `no-store`, the
copy script reads the address from the page text, and the token is never in a
script, a referrer or a log. `GET /print/<token>/windows-script.ps1` makes the
Windows PowerShell script on request and
`GET /print/<token>/apple-profile.mobileconfig` makes the unsigned Apple
configuration profile on request. Both are generated in memory, sent with
`Cache-Control: no-store`, `X-Content-Type-Options: nosniff` and a fixed
`Content-Disposition: attachment` filename with no token or printer name, and
are never written to disk, cached or logged. The script starts with a UTF-8
byte order mark (included in `Content-Length`), has comment lines, sets
`$ErrorActionPreference = 'Stop'`, checks for an existing printer with the
same name (`Get-Printer -Name ... -ErrorAction SilentlyContinue`) and leaves it
untouched if found, saying that nothing was changed and that an old printer
should be removed in Settings and the script run again, otherwise runs
`Add-Printer -IppURL ... -Name ...` inside
`try`/`catch` and prints the result, and waits for a key before closing. Every
literal is a PowerShell single-quoted string from one quoting function that
doubles every single-quote character U+0027, U+2018, U+2019, U+201A and U+201B.
XML-illegal characters and invalid UTF-8 are dropped from the printer display
name for the page and the profile, and every profile text value is XML-escaped.
A printer display name or address with any Unicode control character or
line/paragraph separator (U+2028, U+2029) gets `500` plain with `no-store` and
no attachment, and neither file is generated. The profile has a `Configuration`
payload and one `com.apple.airprint` payload whose `AirPrint` item has the
public URL host name, `ResourcePath` `/print/<token>`, `Port` from the public
URL (443 when absent) and `ForceTLS` true, per Apple's Device Management
schema. Its `PayloadIdentifier` and `PayloadUUID` values are derived
deterministically from the address record id, so the same address always makes
the same profile. The service refuses to start when `public_url` is not https
with a host or contains a path; if a download is requested with a public URL
that is not https with a host, it answers `500` plain and makes nothing.
Only `GET` is allowed on the two download paths; other methods get `405` plain
and never an IPP reply. Unknown, withdrawn, person-removed and printer-removed
tokens get the same plain `404` and `no-store` as `GET /print/<token>`, with no attachment
header and nothing made. Both files contain the personal address and stop
working when that address is withdrawn. Unknown and withdrawn tokens also get
the same IPP `0x0403` answer.

## Tests

The tests start a real TLS server with the test-only certificate in
`testdata/`. They use temporary data folders and never touch a real printer.

```sh
go vet ./... && go test ./...
```

Pairing codes have ten characters in two groups of five, drawn with
`crypto/rand` from digits 2-9 and letters A-Z except I, L and O. This readable
31-character alphabet gives about 49.5 bits of entropy. Lowercase input and
optional dashes or spaces are accepted. Codes are normalized before hashing,
and only their SHA-256 hashes are stored in `pairing.json`; they are single-use
and expire after 15 minutes. Paired print computers, paired printer records,
consumed code hashes and withdrawal records are stored together in
`print_pcs.json`. Only paired print computers are stored in full there;
config-file print computers are stored only as their heartbeat version and
last-seen time, merged by id on startup. A config-file print computer removed
from the config file is therefore never resurrected, and a printer removed
from the config file is not rebuilt as a paired printer. The exchange writes
the new computer, any new paired printer and the consumed code in one atomic
commit. On startup, consumed hashes take precedence if an outstanding code
remains in `pairing.json`; that file is cleaned up on a best-effort basis.
Waiting jobs for a withdrawn printer are marked failed with the detail
`printer removed` after revocation. Job records are saved before their private
files are deleted, and startup or admin queue sweeps retry interrupted job
updates. Paired printer ownership is kept apart from the creating computer: a
paired printer is removed when no paired print computer remains bound to it,
and config-file printers stay. At most 32 pairing codes may be outstanding;
making another returns `429` with a plain message. Heartbeat version/last-seen
state is written no more than once per minute.

Run `print-pc -pair -service <https-url> -code <code> -config <path>` at the
computer being paired. `-queue` chooses the local print queue and `-name`
sets the printer name; `-color` marks a newly paired printer as color capable.
A new printer name sent at pairing must be 1 to 60 characters with no outer
spaces, no tabs or newlines, and only letters, digits, space and `-_.()/&`.
Go's standard library has no Unicode normalisation, so combining marks are
refused: decomposed names and names in scripts that need combining marks, such
as Thai and Hindi, are refused, and accepted names are not guaranteed to be in
one canonical form. A missing or empty name gets `400` with `A printer name is
required.`; a name that is not allowed gets `400` with a plain message that the
printer name was refused and lists the allowed characters; a queue name over
120 characters gets `400` with its own plain message. A new printer name must
also differ, ignoring case, from every existing printer name in the space
(config printers and paired printers); a duplicate gets `400` with `A printer
with this name already exists.` These `400` answers make no printer and leave
the pairing code unused, so it can be tried again. When the service answers
`400`, `print-pc -pair` reports a refused printer name with the allowed
characters and the `-name` hint (or includes a different service message) and
says the pairing code was not used and is still good. Pairing checks that the
config folder can be written before it sends the code. A new config gets
`temp_dir` set to the `tmp` folder next to the config file, plus defaults for
timeout and polling interval. Existing config values are kept unless pairing
replaces them.
