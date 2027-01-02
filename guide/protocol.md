# Open Print Room protocol

Every message the service and a connected system may exchange, for the print PC, the connected system and the member. Version 1, 2027-01-02. Markdown only, no code.

## 1. Conventions

### 1.1 Transport and versioning

- HTTPS only. Certificate checking is on; there is no plain HTTP and no way to turn checking off.
- The service address is written `https://prints.harbour-house.example` in samples.
- Every API path carries the version prefix `v1`: `/print-pc/v1/...` and `/connected/v1/...`. The member and admin browser paths are the fixed paths listed in sections 3, 6 and 7.
- The print PC only makes outbound connections. It has no listening port.

### 1.2 Bodies, content types, size limit

| Message kind | Content type |
|---|---|
| API request and response | `application/json` |
| PDF upload (`POST /jobs`) | `multipart/form-data` |
| PDF download (`GET /print-pc/v1/jobs/{job_id}/file`) | `application/pdf` |
| Member and admin pages | `text/html` |
| Member and admin forms | `application/x-www-form-urlencoded` |

- PDF upload limit: 50 MB. A larger upload gets `413` with code `payload_too_large`.
- JSON is UTF-8.

### 1.3 Auth

- Bearer tokens: one per print PC, one per connected system. Header `Authorization: Bearer <token>`.
- Tokens are stored hashed at rest, compared in constant time, never in URLs and never in logs.
- A print PC token is tied to one print PC id and the printer that print PC is configured for.
- A member session cookie (`opr_member`) and an admin session cookie (`opr_admin`) are separate. Both are `HttpOnly`, `Secure`, `SameSite=Lax`, `Path=/`. One is never accepted in place of the other.
- A member session is set only after a valid pass or personal link, and is tied to the person number and the allowed printers.
- An admin session is set only after admin sign-in, and every admin form carries a CSRF token.

### 1.4 Errors

API errors use this JSON shape:

```json
{"error":{"code":"bad_request","message":"The request could not be understood."}}
```

Messages are plain words. Browser pages show the message as plain text. Nothing in an error contains a stack trace, file name, file content, token, pass, password or session cookie.

| Code | HTTP | When |
|---|---|---|
| `bad_request` | 400 | Missing or invalid field, bad JSON, bad date |
| `unauthorized` | 401 | Missing or wrong bearer token, or no member or admin session |
| `forbidden` | 403 | Token for another print PC, `print_pc` mismatch, bad or missing CSRF, bad pass or link |
| `not_found` | 404 | Unknown job, or a job not offered to this print PC, or unknown person or link |
| `method_not_allowed` | 405 | Wrong method for a known path |
| `conflict` | 409 | The job is not in a state that allows this message, or the building time zone is not set yet for page counts |
| `gone` | 410 | The file has expired and been deleted |
| `payload_too_large` | 413 | PDF over 50 MB |
| `unprocessable` | 422 | Locked or unreadable PDF, printer with `pdf_direct` false, bad job options |
| `internal_error` | 500 | Unexpected failure |

A wrong, expired, used, withdrawn or unknown pass or link gets `403`, a plain message and no cookie. The message does not say which check failed.

### 1.5 Privacy and logging

- Nothing logs a file name, file contents, a bearer token, a pass, a personal link token, a password or a session cookie.
- A job has an opaque random job id. The service does not show or log the uploaded file name.
- The PDF is deleted once the job is `printed`, has `failed` for good, or is `expired`. On `unknown` the file is kept until the member acts or it expires.

### 1.6 Sample values

Samples use Harbour House: person `member-001`; printers `harbour-front` (A4 and A3, color, duplex, `pdf_direct` true), `harbour-copy` (A4, mono, single-sided, `pdf_direct` true) and `harbour-legacy` (`pdf_direct` false); print PC `harbour-front-pc`; job `job-4f2a`.

## 2. Member pass and personal link

### 2.1 Pass payload

The connected system signs a short pass. The payload is JSON with these exact keys:

```json
{"v":1,"person":"member-001","printers":["harbour-front"],"exp":1798880400,"jti":"<random>"}
```

- `v`: integer, must be 1.
- `person`: person number, for example `member-001`. Never a name or email.
- `printers`: non-empty list of known printer ids.
- `exp`: expiry as Unix seconds. Short, for example 5 minutes from issue, and at most 10 minutes ahead of the service clock.
- `jti`: random id, unique per pass, at least 128 random bits, base64url.

### 2.2 Pass string

`base64url(payload)` + `.` + `base64url(HMAC-SHA256(secret, base64url(payload)))`

- `base64url` is RFC 4648 URL-safe base64 without padding.
- The signed bytes are the ASCII bytes of the first part, exactly as sent.
- `secret` is the shared secret between the connected system and the service.
- The pass is one string: `<payload-b64url>.<signature-b64url>`.
- The pass travels in the POST form field `pass` to `POST /enter`. Never in a URL, never in a log, never in a referrer.

### 2.3 Service checks

On `POST /enter` the service checks the pass:

1. Shape: exactly two base64url parts, and the payload parses as JSON with the keys above.
2. `v` is 1.
3. The signature matches HMAC-SHA256 over the first part with the shared secret, compared in constant time.
4. `exp` is in the future by the service clock and at most 10 minutes ahead of it. A pass lives 10 minutes at most; an `exp` already past or more than 10 minutes ahead of the service clock is refused with the same plain message.
5. `jti` has never been used before. Used ids are remembered at least until `exp`.
6. `person` exists.
7. `printers` is a non-empty list of known printer ids.

Any failure: no access, a plain message ("That pass is not valid."), no cookie, status 403. The pass is never logged.

Success: set the `opr_member` session cookie for that person and allowed printers, then `303 See Other` to `/`.

### 2.4 POST /enter

- Who: the member's browser, opened by the connected system with the pass, or by the personal link page.
- Auth: none; the form field `pass` is the credential.
- Request: `application/x-www-form-urlencoded`, exactly one field `pass`. Never a query string, never a path segment.
- Success: `303 See Other`, `Location: /`, and `Set-Cookie: opr_member=<session>; HttpOnly; Secure; SameSite=Lax; Path=/`.
- Failure: `403`, a plain message page, no cookie. Wrong, expired, used, withdrawn and unknown all give the same plain message.

### 2.5 Standalone personal link

Standalone mode works without a connected system. The admin makes one personal link per person.

- Token: a long random value, at least 32 random bytes, base64url. Stored hashed at rest as SHA-256 hex. Tied to the person number and the allowed printers chosen by the admin.
- Link: `https://prints.harbour-house.example/link#<token>`. The token is in the URL fragment, which browsers do not send to the service.
- `GET /link` serves a page that posts the token from the fragment to `POST /enter` as the form field `pass`. A paste box on the same page does the same. The token never travels in a URL request to the service and is never logged.
- The link can be reused until the admin withdraws it. A withdrawn, wrong or unknown token gives no access, a plain message and no cookie, status 403.
- The link gives the same session as a signed pass: the person number and the allowed printers tied to the link.

### 2.6 Admin sign-in and CSRF

- Admin sign-in is separate from member entry. The admin session cookie is `opr_admin`, never `opr_member`.
- `GET /admin/login` shows a password form with a hidden field `csrf`.
- `POST /admin/login` takes `password` and `csrf` as `application/x-www-form-urlencoded`. A wrong password or a bad CSRF token gives `403`, a plain message and no admin session.
- Every admin form, including sign-in, logout, link creation and link withdrawal, carries a hidden field `csrf`. The token on the sign-in form is tied to the pending sign-in; after sign-in it is tied to the admin session. The service compares it in constant time. Missing or wrong: `403`, a plain message, and the action is not done.

## 3. Member page messages

### 3.1 GET /

- Who: the member's browser.
- Auth: `opr_member` session cookie. Without a valid session: `401`, a plain message, no member data.
- Returns an HTML member page with:
  - the member's own queue, only their own jobs;
  - the member's own page total, which is pages x copies of their own `printed` jobs, never another member's;
  - the upload form for `POST /jobs`, offering only the printers allowed in the session;
  - for each job: job id, printer, options (`color` and `paper`), pages, total pages = pages x copies, and state.
- States shown to the member: `queued`, `printing`, `printed`, `failed`, `unknown`, `expired`. A job the service holds as `offered` is shown as `printing`.
- For a job in `unknown` the page shows exactly: "We are not sure this printed. Please look at the printer." and a button to print again (`POST /jobs/{job_id}/again`).
- Never shows another member's queue, total or job.

### 3.2 POST /jobs

- Who: the member's browser, upload form.
- Auth: `opr_member` session cookie.
- Content type: `multipart/form-data`.
- Fields:

| Field | Value |
|---|---|
| `file` | the PDF, up to 50 MB |
| `printer` | a printer id in the session's allowed printers |
| `copies` | integer 1 to 99 |
| `color` | `true` or `false` |
| `sides` | `one-sided`, `two-sided-long-edge` or `two-sided-short-edge` |
| `duplex` | `true` or `false` (accepted for older forms) |
| `paper` | `A4` or `A3` |
| `upload_id` | one-time upload number, random per form |

- The service counts pages from the PDF at upload. A PDF that cannot be counted or is locked with a password is refused here in plain words (`422`), and no job is made.
- A printer not in the session's allowed printers is refused (`422`). A printer with `pdf_direct` false is refused in plain words (`422`): it does not take PDF directly.
- Bad field values: `400` plain message. PDF over 50 MB: `413` plain message.
- Success: `303 See Other` to `/`. The member page after the redirect shows the new job, `pages`, and total pages = pages x copies before anything is printed. The job starts in `queued`.
- The upload form carries a one-time upload number in the hidden field `upload_id`, random per form. The same number sent twice gives the first job and no second job.
- The uploaded file name is not shown and not logged. The job id is opaque and random.
- The option names are always `color` and `paper`, in lower case as written, in the upload form, the job, the printer offer and the page-counts split. `color` `true` is color and `false` is black and white.

### 3.3 POST /jobs/{job_id}/again

- Who: the member's browser, the "print again" button on an `unknown` job.
- Auth: `opr_member` session cookie. The job must belong to the same member, otherwise `404`.
- Only for a job in state `unknown` whose file has not expired. Otherwise `409` (wrong state) or `410` (file expired) with a plain message.
- Creates a new job with a new job id from the same stored file and the same options, in state `queued`. The old job stays `unknown`. The old job id is never reused.
- This is the only way a job is printed again. The print PC never prints again by itself.
- Success: `303 See Other` to `/`. The member page shows the new job with its pages and total pages.

### 3.4 GET /link

- Who: the member's browser, opening a personal link.
- Auth: none.
- Returns an HTML page with no member data. It posts the token from the URL fragment to `POST /enter` in the field `pass`. The page also has a paste box that posts `pass` to `POST /enter`.
- The token never reaches the service in a URL request.

### 3.5 IPP personal printer address

- The admin makes addresses per person and printer. Several active addresses per person, printer and kind are allowed. Each address has a plain-text name given by the admin, required when making an address, at most 60 characters, with no control or format characters, escaped wherever it is shown; an address made before names existed loads and is shown as `Printer address`. The kind is `monochrome` (shown as `B&W`, the default) or `color`; a color address can only be made for a printer that supports color. The address is `https://prints.harbour-house.example/print/<token>`. The token has 128 random bits and is 32 hexadecimal characters. The admin page shows it once after making or replacing an address. Only its SHA-256 hash is stored. The token is never logged or used as a job name.
- The admin can replace or withdraw one address at a time. Replace keeps the address name and kind, withdraws the old address and shows the new token once; the old token stops working at once. Withdraw works at once and leaves the person's other addresses working. Jobs already accepted from a withdrawn or replaced address and their page counts are kept. An unknown, withdrawn, person-removed or printer-removed token gets the same IPP `client-error-not-authorized` response (`0x0403`) with an identical body.
- `GET /print/{token}` is the "Add the printer" page for the browser. It shows the printer display name (with XML-illegal characters and invalid UTF-8 dropped), the address name, the personal address, a **Copy address** button, two download links and the numbered steps for Windows 10/11, Mac and iPhone/iPad in [add-printer.md](add-printer.md). The page sends `Cache-Control: no-store` and `Referrer-Policy: no-referrer` with the same CSP as every page. The copy script reads the address from the page text and makes no request; the token is never in a script, a request, a referrer or a log. An unknown or withdrawn token gets `404` plain text with `Cache-Control: no-store` and the same body as any other unknown token.
- `GET /print/{token}/windows-script.ps1` and `GET /print/{token}/apple-profile.mobileconfig` are the two one-click files, made in memory on request for that active address. Both send `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer` and a fixed `Content-Disposition: attachment` filename (`open-print-room-printer.ps1` or `open-print-room-printer.mobileconfig`) that carries no token, printer name or other data. The Windows script is `text/plain; charset=utf-8` and starts with a UTF-8 byte order mark (bytes EF BB BF), which is included in `Content-Length`: comment lines say what it does, how to run it (right-click, Run with PowerShell) and the Settings > Printers & scanners fallback. The script sets `$ErrorActionPreference = 'Stop'`, checks for an existing printer with the same name with `Get-Printer -Name '<printer display name>' -ErrorAction SilentlyContinue` and, if one exists, prints a plain message that a printer with this name already exists and nothing was changed, adding that an old printer should be removed in Settings and the script run again, without removing, changing or re-adding it. Otherwise it runs `Add-Printer -IppURL '<address>' -Name '<printer display name>'` in `try`/`catch`, prints a plain success line or the error text (`$_.Exception.Message`) on failure, and both paths wait for a key with `Read-Host -Prompt 'Press Enter to close'`. Every literal is a PowerShell single-quoted string from one quoting function that doubles every single-quote character U+0027, U+2018, U+2019, U+201A and U+201B, and nothing else is interpolated. The Apple profile is `application/x-apple-aspen-config`: an unsigned XML property list with a top-level `Configuration` payload and one `com.apple.airprint` payload. Per Apple's current Device Management schema (<https://developer.apple.com/documentation/devicemanagement/airprint> and <https://developer.apple.com/documentation/devicemanagement/airprint/airprintitem>), the `com.apple.airprint` payload carries an `AirPrint` array with one dictionary whose `IPAddress` is the host name from the public URL (no scheme), `ResourcePath` is `/print/<token>`, `Port` is the integer port from the public URL (`443` when the URL has no port) and `ForceTLS` is `true`. The top-level and payload `PayloadIdentifier` values are `org.openprintroom.printer.profile.<record id>` and `org.openprintroom.printer.airprint.<record id>`, and their `PayloadUUID` values are version 4 RFC 4122 shaped UUIDs derived deterministically from a SHA-256 of a fixed domain string plus the address record id, so the same address always produces the same identifiers and UUIDs and a different address produces different ones; the payload `PayloadDisplayName` and the top-level `PayloadDisplayName` are the printer display name, the top-level `PayloadDescription` is fixed text and `PayloadOrganization` is `Open Print Room`. Every text value has XML-illegal characters and invalid UTF-8 dropped and is XML-escaped, so the profile is always well-formed XML. A printer display name or address with any Unicode control character or line/paragraph separator (U+2028, U+2029) gets `500` plain text with `Cache-Control: no-store` and no attachment header, and neither file is generated; the characters are refused rather than silently dropped. The service refuses to start when `public_url` is not https with a host or contains a path (only the scheme and host are allowed, for example `https://prints.example`); if a download is requested with a public URL that is not https with a host, it gets `500` plain text with `Cache-Control: no-store` and nothing is generated. Both paths accept `GET` only; any other method gets `405` plain text with `Cache-Control: no-store` and never an IPP reply. An unknown, withdrawn, person-removed or printer-removed token gets the same plain `404` answer as `GET /print/{token}`, with no attachment header and nothing generated. The files contain the personal address, so they are credentials: nothing about them is written to disk, cached or logged, the page warns not to share them, and withdrawing the address makes the file stop working.
- The address accepts `POST /print/<token>` with `Content-Type: application/ipp` over the normal public HTTPS service. GET is the Add the printer page above. Other non-POST methods get HTTP `405`; a wrong content type gets HTTP `400` with a plain message. Successful IPP exchanges and IPP errors use HTTP `200`, `application/ipp`, and `Cache-Control: no-store`.
- The IPP endpoint accepts versions 1.1 and 2.0. Other versions get `server-error-version-not-supported` (`0x0503`). A bad header gets `client-error-bad-request` (`0x0400`). When readable, refused headers and requests are answered with the caller's request-id. Unsupported operations get `server-error-operation-not-supported` (`0x0501`).
- Unsupported document formats get `client-error-document-format-not-supported` (`0x040A`); malformed PDF or PWG Raster gets `client-error-document-format-error` (`0x0411`); unsupported values get `client-error-attributes-or-values-not-supported` (`0x040B`); malformed requests get `client-error-bad-request` (`0x0400`); oversized documents get `client-error-request-entity-too-large` (`0x0408`). Unexpected failures get `server-error-internal-error` (`0x0500`).

| Operation | Code | Purpose |
|---|---:|---|
| Get-Printer-Attributes | `0x000B` | Read printer capabilities |
| Validate-Job | `0x0004` | Check job options |
| Print-Job | `0x0002` | Submit one document and make a job |
| Create-Job | `0x0005` | Make a waiting job |
| Send-Document | `0x0006` | Send the document for a waiting job |
| Get-Job-Attributes | `0x0009` | Read one of this address's jobs |
| Get-Jobs | `0x000A` | List this address's person's jobs for this printer |
| Cancel-Job | `0x0008` | Cancel a job before printing |

- Each personal printer address has a kind: monochrome (the default, shown as `B&W`) or color. A monochrome address advertises monochrome only, clamps color off and prints `print-color-mode=color` in monochrome. A color address advertises monochrome and color. The monochrome address uses the configured printer name; the color address appends ` color` in `printer-name`, `printer-info` and `printer-make-and-model`. Several active addresses per person, printer and kind are allowed; replacing or withdrawing one works per address. The printer advertises supported values only: attributes the service does not implement are omitted, except PWG 5100.14 required attributes that have a standard "not supported" value (out-of-band no-value, zero for `document-password-supported`, and the keyword `none` for `ipp-features-supported`). `printer-up-time`, `time-at-creation` and `time-at-processing` are Unix seconds.
- `document-format-supported` is `application/pdf` and `image/pwg-raster`; PDF is the main format. `print-color-mode-supported` is `monochrome` on a monochrome address, plus `color` on a color address. The default is `monochrome`. `sides-supported` is `one-sided`, plus `two-sided-long-edge` and `two-sided-short-edge` for a duplex printer; the default is `one-sided`. `pages-per-minute-color` is advertised only on a color address (RFC 8011 section 5.4.37).
- The service does not claim the IPP Everywhere profile in full. `ipp-features-supported` is answered with the keyword `none`: PWG 5100.14 Table 6 requires the attribute, but the `ipp-everywhere` feature keyword is not claimed until a client needs it. The CTO tests Mac and Windows without it; if a client needs it, it is added back here with that client named. The operations and document formats listed above are what the service supports. In CI, `get-printer-attributes.test` passes and the full `ipp-everywhere.test` runs report-only, with these known gaps: request-id 0 handling, Cancel-My-Jobs, Close-Job and Identify-Printer, `image/jpeg`, identify actions, `ipp-features-supported` keyword `none` instead of the `ipp-everywhere` keyword, `preferred-attributes-supported`, `multiple-operation-time-out-action`, keyword `overrides-supported`, `page-ranges-supported=true`, `printer-get-attributes-supported=document-format`, omitted attributes (`job-account-id`, `job-accounting-user-id`, `job-password-encryption-supported`, `job-retention-period`, `printer-charge-info`, `printer-charge-info-uri`, `printer-mandatory-job-attributes`), and the printer alert, geo-location, icons and supply attributes.
- `media-supported`, `media-ready` and `media-default` use `iso_a4_210x297mm` and `iso_a3_297x420mm` for configured sizes, with A4 as the default. `media-col-database`, `media-col-default` and each of `media-bottom-margin-supported`, `media-left-margin-supported`, `media-right-margin-supported` and `media-top-margin-supported` use margins of 423 (hundredths of a millimetre). The printer does not advertise borderless printing.
- `copies-supported` is 1 to 99, with default 1. `pwg-raster-document-type-supported` is `sgray_8` on a monochrome address, plus `srgb_8` and `cmyk_8` on a color address. `pwg-raster-document-sheet-back` is `normal`. A `requested-attributes` subset is honoured.
- Job options apply to Validate-Job, Print-Job, Create-Job and Send-Document. `copies` is 1 to 99, default 1; the print PC sends the count as PJL `QTY` so copies are collated. `sides` accepts `one-sided` (default), `two-sided-long-edge` or `two-sided-short-edge`; other values are refused. `two-sided-short-edge` sets the short-edge binding; `one-sided` and `two-sided-long-edge` clear it. Both duplex choices use the same sheets and price. `print-color-mode` accepts `color`, `monochrome` or `auto`; missing and `auto` mean monochrome. On a monochrome address, `color` is printed in monochrome.
- `media` accepts the standard names above and short names `A4` and `A3`. `media-col` accepts `media-size` dimensions in hundredths of a millimetre or `media-size-name`. A `media-col` without a size, including one with only source or type, uses the default paper. Unsupported sizes are refused. Standard values for `print-quality`, `printer-resolution`, `multiple-document-handling` and `orientation-requested` are tolerated.
- `requesting-user-name`, `job-name` and `document-name` are never stored, logged or echoed. Jobs always use the name `job`.
- PDF is accepted directly; PWG Raster is converted to PDF. Raster support is `sgray_8` on a monochrome address, plus `srgb_8` and `cmyk_8` on a color address, at 8 bits, plus black at 1 bit. Other formats are refused. The document and converted PDF are each limited to 50 MB, and documents are limited by `protocol.MaxPages`. Print-Job streams through a temporary file, which is removed on every path. A refused request stores nothing.

#### Waiting jobs, retries and rate limits

- Create-Job always makes a new waiting job with a new job-id. It is not queued, counted or printed until Send-Document arrives with `last-document=true`. A waiting job expires after 5 minutes, at most 30 waiting jobs are allowed per address, and a restart preserves its original expiry.
- Send-Document requires `last-document=true`; a missing or false value gets `client-error-attributes-or-values-not-supported` (`0x040B`).
- Send-Document uses the job-id as its memory and does not compare request-ids. Repeating a successful Send-Document for that job-id and address with the same document hash returns success and the same job. A different hash gets `client-error-not-possible` (`0x0404`). An unknown, expired or other address's job-id gets `client-error-not-found` (`0x0406`). A Send-Document for a job opened by Create-Job is never refused by rate limiting.
- Print-Job is a repeat only when the address, request-id, document hash and options all match a request from the last 60 seconds, including the duplex binding. That repeat returns the same job. Every other request makes a new job, including one with a new request-id. It never returns `client-error-bad-request` (`0x0400`) just because the request-id was seen before. Durable state is saved before a job is visible.
- Only Create-Job and Print-Job count toward the limit of 60 per minute per address. Over the limit gets `server-error-busy` (`0x0507`). Validate-Job, Send-Document, Get-Printer-Attributes, Get-Job-Attributes, Get-Jobs and Cancel-Job do not count.
- A waiting job appears in Get-Job-Attributes and Get-Jobs as pending (`job-state` 3) with `job-state-reasons` `job-incoming`. Get-Jobs with `which-jobs=not-completed` includes it. After Send-Document the queued job appears once.

#### Job states and counting

- Get-Jobs and Get-Job-Attributes show only jobs belonging to the address's person and printer. IPP states map as follows: queued and offered to pending (3); printing to processing (5); printed to completed (9); failed to aborted (8); unknown to processing-stopped (6); expired to canceled (7).
- Printed, failed and expired jobs leave the IPP view at once: Get-Jobs omits them and Get-Job-Attributes returns `client-error-not-found` (`0x0406`). Their stored records, page counts and admin history stay. RFC 8011 section 5.3.7.2 permits zero-second Job Retention and Job Removal phases; the service advertises no `job-retention-period` attribute. Live queued, offered and printing jobs stay visible.
- Cancel-Job works only before printing. Canceling a queued or offered job removes it from the queue and deletes its document, then marks it failed with detail `canceled`; the job then leaves the IPP view. Canceling a waiting job removes it. Printing and unknown jobs get `client-error-not-possible` (`0x0404`). Printed, failed and expired jobs return success (`0x0000`) without changing the stored record, file or counts. Unknown or other-address job ids get `client-error-not-found` (`0x0406`).
- Color jobs on a color address count as color when sent. `auto` and a missing print-color-mode count as monochrome, and a monochrome address stores a `color` request as monochrome. A page sent as color without color on it is a later ticket. Pages are counted from the document when the printer reports nothing (section 5.3).
- The one-time page shown after making or replacing an address links back to `/admin`, sends `Cache-Control: no-store`, and has the same Copy address button, download links and steps as `GET /print/{token}`. It links to the Add the printer page for the new address. The page also records the last-used time of the address when the IPP endpoint, the Add the printer page or either download path is used, saved at most once a minute.


## 4. Print PC messages

Base path `/print-pc/v1`. Every request carries `Authorization: Bearer <print PC token>`. A missing or wrong token gets `401` with code `unauthorized`, and the token is never logged. A token is tied to one print PC and the printer that print PC is configured for. The print PC only makes outbound HTTPS calls and has no listening port.

### 4.1 POST /print-pc/v1/claim

Long-poll for the next job for this print PC's printer.

Request body:

```json
{"print_pc":"harbour-front-pc","wait_seconds":25}
```

- `print_pc` must match the print PC the token belongs to, otherwise `403` with code `forbidden`.
- `wait_seconds`: integer 0 to 30, sample 25. The service waits up to this many seconds for a queued job for this print PC's printer.

Response `200` with a job:

```json
{"job_id":"job-4f2a","printer_id":"harbour-front","pages":2,"copies":2,"color":true,"duplex":true,"paper":"A4","size":12345,"sha256":"<lowercase hex of the PDF>"}
```

Response `204 No Content` when no job is waiting within `wait_seconds`.

Rules:

- `pages` is PDF pages, `copies` is copies, and total pages = pages x copies. `size` is the PDF byte count. `sha256` is the lowercase hex SHA-256 of the PDF bytes.
- `duplex_binding` is `short-edge` for a short-edge duplex job and omitted otherwise; the print PC prints short-edge jobs with PJL `BINDING=SHORTEDGE`.
- A job is offered to one print PC only, for the printer that print PC is configured for.
- On claim the job moves from `queued` to `printing`: the claim is the offer. The state shape also has `offered` for the moment the job is held by that one print PC. A job in state `printing` or `offered` is never offered again.
- A job that has been offered is held by that print PC. After a lost connection the print PC uses `GET /print-pc/v1/jobs/{job_id}/state` to find out what happened before doing anything else.

### 4.2 GET /print-pc/v1/jobs/{job_id}/file

- Who: the print PC the job was offered to.
- Auth: print PC bearer token.
- Returns `200`, `application/pdf`, the exact PDF bytes uploaded, with `Content-Length` set. No original file name is sent in a header or logged.
- Unknown job, or a job not offered to this print PC: `404` with code `not_found`. This does not reveal another print PC's job.
- Job not yet offered: `409` with code `conflict`.
- File expired or deleted: `410` with code `gone`.
- Only the print PC the job was offered to can download the file.

### 4.3 GET /print-pc/v1/jobs/{job_id}/state

- Who: the print PC the job was offered to.
- Auth: print PC bearer token.
- Returns `200`:

```json
{"job_id":"job-4f2a","state":"queued"}
```

- Shape: `{"job_id":"...","state":"queued|offered|printing|printed|failed|unknown|expired"}`.
- `state` is one of `queued`, `offered`, `printing`, `printed`, `failed`, `unknown`, `expired`.
- Unknown job, or a job not offered to this print PC: `404` with code `not_found`.
- This is the answer to "what happened" after a lost connection. The print PC asks this before sending anything again and never prints a job a second time by itself.

### 4.4 POST /print-pc/v1/jobs/{job_id}/report

- Who: the print PC the job was offered to.
- Auth: print PC bearer token.
- Request body:

```json
{"result":"printed","pages_printed":4,"event_pages":null,"detail":"Printed on harbour-front."}
```

- Shape: `{"result":"printed|failed|unknown","pages_printed":N,"event_pages":N or null,"detail":"..."}`.
- `result`: `printed`, `failed` or `unknown`.
- `pages_printed`: integer, PDF pages x copies counted on the print PC.
- `event_pages`: always `null` on this print route. Windows reports one page for every job passed through it, so this value is never used for a check.
- `detail`: plain words, short, never a file name or file content.

Rules:

- Idempotent per job id: the first report wins. A repeat returns `200` with the stored first result and changes nothing, even if the repeated values differ.
- Response `200`:

```json
{"job_id":"job-4f2a","result":"printed","pages_printed":4,"event_pages":null,"mismatch":false}
```

- `pages_printed` is the PDF page count multiplied by copies. `event_pages` never affects the result or detail.
- `unknown` is only when the print PC cannot tell whether the page came out. The print PC never prints again by itself.
- `printed`: the job state becomes `printed` and the file is deleted. `failed`: the job state becomes `failed` (failed for good) and the file is deleted. `unknown`: the job state becomes `unknown` and the file is kept until the member acts or it expires.
- A job in `printing` with no report for 30 minutes (the setting `stuck_after_minutes`, default 30) becomes `unknown`. The member sees "We are not sure this printed. Please look at the printer." and may press print again.
- A first report from the same print PC is accepted from `unknown` and also from `expired`, so printed pages always count. A repeat report is still idempotent: the first report wins. If the member already pressed print again, both jobs count when both are reported printed.
- A job that was never offered to this print PC cannot be reported: `404` or `409` with a plain message.

### 4.5 POST /print-pc/v1/heartbeat

Request body:

```json
{"print_pc":"harbour-front-pc","version":"1.0.0"}
```

- `print_pc` must match the token's print PC, otherwise `403` with code `forbidden`.
- `version` is the print PC program version, at most 64 bytes with no control characters; otherwise `400` with code `bad_request`.
- Response `200`:

```json
{"print_pc":"harbour-front-pc","ok":true}
```

- No file data and no token in logs.

### 4.6 Job states and lost connections

| State | Meaning | Member sees |
|---|---|---|
| `queued` | waiting for a print PC | queued |
| `offered` | handed by `claim` to its one print PC; never offered again | printing |
| `printing` | the print PC has the job and is printing | printing |
| `printed` | the print PC reported printed | printed |
| `failed` | the print PC reported failed for good | failed |
| `unknown` | the print PC cannot tell whether the page came out | unknown |
| `expired` | ran out of time; file deleted | expired |

Transitions:

- `queued` to `printing` on claim (offered to one print PC only), then to `printed`, `failed` or `unknown`.
- Unclaimed jobs become `expired` when their time runs out.
- An `unknown` job whose file is not printed again becomes `expired` when its time runs out.
- A job in `printing` with no report for 30 minutes (`stuck_after_minutes`, default 30) becomes `unknown`; the member sees "We are not sure this printed. Please look at the printer." and may press print again.
- A late first report from the same print PC is accepted from `unknown` and also from `expired`, so printed pages always count. A repeat report is still idempotent: the first report wins. If the member already pressed print again, both jobs count when both are reported printed.
- A job in state `printing` is never offered again. A job in state `offered` is never offered again either.
- `unknown` is only when the print PC cannot tell whether the page came out.
- After a lost connection the print PC calls `GET /print-pc/v1/jobs/{job_id}/state` before doing anything else. It never prints the same job again by itself.
- The member's "print again" makes a new job id from the same file, if the file has not expired. The old job stays `unknown`.

## 5. Connected system messages

Base path `/connected/v1`. Every request carries `Authorization: Bearer <connected-system token>`. A missing or wrong token gets `401` with code `unauthorized`, and the token is never logged. The connected system never gets a file.

### 5.1 GET /connected/v1/people

Returns `200`:

```json
[{"person":"member-001","company":"Harbour House"}]
```

- `person` is a person number, never a name or email. `company` is plain text and may be empty.
- Person numbers are unique. A config file with the same person number twice is refused at start, and the error names the duplicate number.
- An empty list is `[]`.

### 5.2 GET /connected/v1/printers

Returns `200`:

```json
[{"id":"harbour-front","name":"Front office","paper":["A4","A3"],"color":true,"duplex":true,"pdf_direct":true},{"id":"harbour-copy","name":"Copy room","paper":["A4"],"color":false,"duplex":false,"pdf_direct":true},{"id":"harbour-legacy","name":"Back office","paper":["A4"],"color":false,"duplex":false,"pdf_direct":false}]
```

- `paper` is the list of supported sizes, `A4` or `A3`.
- `color` and `duplex` say what the printer can do.
- `pdf_direct` false means the printer does not take PDF directly: an upload to it is refused in plain words (`422`).

### 5.3 GET /connected/v1/page-counts

Query: `?from=2027-01-01&to=2027-01-31`.

- `from` and `to` are ISO dates `YYYY-MM-DD`, both inclusive, and `from` is not after `to`. Missing or invalid: `400` with code `bad_request` and a plain message.
- The dates are local calendar dates in the building's time zone, an IANA time zone name in the admin settings (for example `Pacific/Auckland`) (section 6.3). There is no default time zone. When no zone is set yet the answer is `409` with code `conflict` and the plain message `The building time zone is not set yet. Set the building time zone first.` The admin page uses the same rule and shows the same message in its page counts section, with no counts, while the rest of the page renders.
- A job belongs to the local date it reached `printed` in the zone that was set at that moment. That local date is fixed in the job record when it is printed (`printed_local_date`), so changing the building time zone later never moves a printed job to another day, week or month: re-querying an earlier period after a zone change returns the same dates and totals. A job printed before any zone was set gets its local date fixed once, in the first zone that is set, and never moves after a later change. Changing the zone applies to jobs printed from then on and to the default current-month view on the admin page.
- Returns `200` with the zone used and the people list:

```json
{"time_zone":"Pacific/Auckland","people":[{"person":"member-001","pages":3,"jobs":1,"two_sided_sheets":1,"one_sided_sheets":1,"split":[{"company":"Harbour House","printer":"harbour-front","paper":"A4","color":true,"sides":"two-sided","pages":3,"jobs":1,"two_sided_sheets":1,"one_sided_sheets":1}],"days":[{"date":"2027-01-01","pages":3,"jobs":1,"two_sided_sheets":1,"one_sided_sheets":1,"split":[{"company":"Harbour House","printer":"harbour-front","paper":"A4","color":true,"sides":"two-sided","pages":3,"jobs":1,"two_sided_sheets":1,"one_sided_sheets":1}]}],"weeks":[{"week_start":"2027-01-01","week_end":"2027-01-03","pages":3,"jobs":1,"two_sided_sheets":1,"one_sided_sheets":1,"split":[{"company":"Harbour House","printer":"harbour-front","paper":"A4","color":true,"sides":"two-sided","pages":3,"jobs":1,"two_sided_sheets":1,"one_sided_sheets":1}]}]}]}
```

- `time_zone` is the IANA name of the building time zone the counts were computed in, next to the `people` list. It is present on every `200`, also when the period has no printed jobs and `people` is `[]`.

- `pages` = pages x copies of that person's `printed` jobs in the period. `jobs` = number of `printed` jobs in the period.
- `split` has one entry per `company`/`printer`/`paper`/`color`/`sides` combination with printed jobs. Each bucket has `pages`, `jobs`, `two_sided_sheets` and `one_sided_sheets`. `days` contains those totals and a split for each local date. `weeks` contains the same totals and split with `week_start` and `week_end`.
- Weeks start Monday and never cross a month boundary. The first and last weeks are clipped to the month and requested date range. January 2027 starts with January 1 to 3, then January 4 to 10.
- `color` `true` is color and `false` is black and white. `paper` is `A4` or `A3`.
- For each split entry, `pages` = pages x copies of that person's `printed` jobs in the period with those options, and `jobs` = number of those printed jobs.
- Split entries are ordered by company, printer, paper, color (`true` before `false`) and sides. Days and weeks are ascending.
- The sum of `split[].pages` equals `pages`, and the sum of `split[].jobs` equals `jobs`.
- Options and printer come from the stored job. Company is snapshotted when the job is accepted. Copies are included in pages and sheet totals.
- A one-sided job contributes pages x copies one-sided sheets. A two-sided job contributes floor(pages / 2) two-sided sheets and pages mod 2 one-sided sheets per copy.
- Only printed jobs count. Queued, failed, unknown and expired jobs are never counted.
- People with no printed jobs in the period are omitted.

Time zone example: in `Pacific/Auckland` (UTC+13 in January) a job printed at `2026-12-31T20:00:00Z` is `2027-01-01 09:00` local and belongs to January 2027. In `UTC` the same job belongs to December 2026. A New Zealand month starts 13 hours before UTC, so `?from=2027-01-01&to=2027-01-31` in `Pacific/Auckland` starts at `2026-12-31T11:00:00Z` and ends at `2027-01-31T11:00:00Z` (exclusive). The local date is fixed in the job record when it is printed, so changing the zone from `Pacific/Auckland` to `UTC` later does not move that job into December 2026: it stays in January 2027.

## 6. Admin messages

The admin runs the settings page. The admin session cookie is `opr_admin`, separate from `opr_member`. Every admin form carries a hidden field `csrf` tied to the admin session and compared in constant time. A missing or wrong CSRF token gets `403`, a plain message, and the action is not done.

### 6.1 GET /admin/login

- Auth: none.
- Returns an HTML sign-in form with a hidden field `csrf`.

### 6.2 POST /admin/login

- Auth: none; the password is the credential.
- Form fields: `password`, `csrf`.
- Success: `303 See Other` to `/admin`, sets the `opr_admin` session cookie (`HttpOnly`, `Secure`, `SameSite=Lax`, `Path=/`).
- Failure: `403`, a plain message, no cookie.
- At most 5 wrong passwords in 15 minutes are allowed for the whole service, then sign-in waits until the window passes. The refusal uses the same plain text as a wrong password. After the window sign-in works again.

### 6.3 GET /admin

- Auth: `opr_admin` session cookie. Without a valid session: `401`, a plain message, no settings data. A member session (`opr_member`) never gets the admin page.
- Returns the HTML settings page: people and their companies, printers, print PCs, connected system, personal links, the building time zone, the job queue and page counts per person.
- Each person has a company form at `POST /admin/people/{person}/company`. It requires the admin session and `csrf`; the company is plain text, may be empty, and is saved as an override in `data_dir/settings.json`. Saving the time zone alone stores no companies. An override wins over the company in the config file, including an explicit empty override saved by submitting an empty company. There is no admin control to remove an override; to follow the config file again, remove the person's entry from `companies` in `settings.json` and restart. Invalid control characters or text over 200 bytes is refused.
- The building time zone is an admin setting: an IANA time zone name, for example `Pacific/Auckland`. There is no default and no UTC fallback. The service starts and runs with no zone set: pairing, uploads, the admin page and print PC polling work, but no page counts are produced. Until a zone is set, the page shows the form with an empty `time_zone` value and the plain message `The building time zone is not set yet. Set the building time zone first.` in the time zone section, and the page counts section shows the same message and no counts; the rest of the page renders as usual. Page counts use the zone to decide which local date a job belongs to and which local dates `from` and `to` cover (section 5.3).
- The **Print computers** list shows id, printer name, version, last-seen time in the building time zone (UTC for display only while no zone is set) and status (`never seen`, `up to date` or `behind`). Paired computers have a CSRF-protected withdraw button; next to it the page says "Waiting print jobs of this printer are cancelled." Withdrawing stops all waiting jobs of that printer, also when a second computer serves it. Config-file computers are read-only. The **Add a print computer** form makes a one-time pairing code.
- The settings page has a form `POST /admin/settings/timezone` with hidden field `csrf` and field `time_zone`. Success: `303 See Other` to `/admin`; the zone is stored in `data_dir/settings.json` and wins over the config file, and page counts work from then on. Saving the first zone also fixes the local date of jobs printed before any zone was set, once, in that zone. A later change applies to jobs printed from then on and to the default current-month view, never to already printed jobs. An empty value, `Local`, or an invalid or unknown time zone name is refused in the settings with `400` and a plain message, and the setting is not changed. An unknown zone is refused, never guessed.
- The job queue lists all jobs, newest first, with ties broken by job id so the order is always the same. Each job shows its job id, person, printer, options (`color`, `paper`, copies), `pages`, total pages = pages x copies, state (an `offered` job is shown as `printing`), created time and, when printed, printed time. Times are shown in the building time zone (UTC for display only while no zone is set). The queue never shows a file name or file content.
- The page counts section uses the same helper and response totals, split dimensions, per-day and per-week sums as `GET /connected/v1/page-counts` (section 5.3), including the same rule when the building time zone is not set: it shows the plain message and no counts, and the rest of the page still renders. People with no printed jobs in the period are omitted. When a zone is set the section shows the zone used. A missing `from` or `to` (one given and the other absent), an invalid date, or `from` after `to` gives `400` with a plain message and no data. With no zone set and no dates given, the page counts section shows the not-set message without a date error.
- The page renders without JavaScript and everything shown is HTML-escaped.
- The personal printer addresses section lists every address, active and withdrawn, with its id, person, name (or `Printer address` when unnamed), kind (`B&W` or `color`), printer id and name, created date and last used time when known (`last used never` otherwise). Each active address has its own CSRF-protected Replace and Withdraw forms; Withdraw asks for confirmation. There may be several active addresses per person, printer and kind. The page always offers a make-new form for every person, printer and kind, with a required name field of at most 60 characters and the kind defaulting to B&W; color is only offered for a color printer. A blank or whitespace-only name is refused with `400` and a plain message, and nothing is made. Making or replacing one shows the new address once on a `201` page; that page links back to `/admin`, links to the Add the printer page, has the same download links as `GET /print/{token}`, and is not cached. Only the SHA-256 token hash is stored. Withdrawal takes effect at once and leaves the person's other addresses working. The admin page never shows an address token.

### 6.4 POST /admin/logout

- Auth: `opr_admin` session cookie and `csrf`.
- Clears the admin session. `303 See Other` to `/admin/login`.

### 6.5 POST /admin/people/{person}/links

- Auth: `opr_admin` session cookie and `csrf`.
- Form field: `printers`, one or more known printer ids allowed for this link.
- Creates a personal link for `person`, who must exist (otherwise `404`). Returns `201` with an HTML page showing the link once: `https://prints.harbour-house.example/link#<token>`. The service stores only the SHA-256 hex hash of the token.
- The link can be reused until the admin withdraws it.

### 6.6 POST /admin/people/{person}/links/{link_id}/withdraw

- Auth: `opr_admin` session cookie and `csrf`.
- Marks the link withdrawn. `303 See Other` to `/admin`. A withdrawn link gets no access.
- Unknown person or link: `404` with a plain message.

## 7. Summary table of every message

Paths are relative to the service address. Every API path has the `v1` prefix.

| Method | Path | Who sends it | Auth | What it returns |
|---|---|---|---|---|
| POST | `/enter` | Member's browser, from a connected system's pass or the personal link page | Form field `pass` (no cookie) | `303` to `/` with `opr_member` session cookie; or `403` plain message and no cookie |
| GET | `/link` | Member's browser, opening a personal link | None | HTML page that posts the personal link token as `pass` to `POST /enter` |
| GET | `/` | Member's browser | `opr_member` session cookie | The member's own queue and own page total |
| POST | `/jobs` | Member's browser | `opr_member` session cookie | `303` to `/` with the member page showing pages and total pages = pages x copies, job `queued`; or plain refusal |
| POST | `/jobs/{job_id}/again` | Member's browser | `opr_member` session cookie, own job | `303` to `/` with a new job id for an `unknown` job; or plain refusal |
| GET | `/print/{token}` | Member's or admin's browser | Personal printer address token in the URL | HTML Add the printer page with the printer name, address name, address, Copy address button, two download links and steps; the `Add-Printer` command shown for the Windows script is quoted with the same PowerShell single-quote function as the script and then HTML-escaped; `Cache-Control: no-store`; unknown or withdrawn token `404` plain |
| GET | `/print/{token}/windows-script.ps1` | Member's or admin's browser | Personal printer address token in the URL | PowerShell script attachment (`text/plain; charset=utf-8`), fixed filename, `Cache-Control: no-store`; unknown or withdrawn token `404` plain; other methods `405` plain |
| GET | `/print/{token}/apple-profile.mobileconfig` | Member's or admin's browser | Personal printer address token in the URL | Unsigned Apple configuration profile attachment (`application/x-apple-aspen-config`), fixed filename, `Cache-Control: no-store`; unknown or withdrawn token `404` plain; other methods `405` plain |
| POST | `/print/{token}` | IPP client | Personal printer address | IPP `application/ipp`; Get-Printer-Attributes, Validate-Job, Print-Job, Create-Job, Send-Document, Get-Job-Attributes, Get-Jobs or Cancel-Job |
| GET | `/admin/login` | Admin's browser | None | Admin sign-in form with CSRF token |
| POST | `/admin/login` | Admin's browser | Password and CSRF token | `303` to `/admin` with `opr_admin` session cookie; or `403` plain message, no cookie |
| GET | `/admin` | Admin's browser | `opr_admin` session cookie | Admin settings page, including the building time zone (no default; empty field and not-set message until set) |
| POST | `/admin/settings/timezone` | Admin's browser | `opr_admin` session cookie and CSRF token | `303` to `/admin`, building time zone saved in `data_dir/settings.json` and page counts enabled; or `400` plain message and the setting unchanged (empty, `Local` or unknown zone) |
| POST | `/admin/logout` | Admin's browser | `opr_admin` session cookie and CSRF token | `303` to `/admin/login`, admin session cleared |
| POST | `/admin/people/{person}/links` | Admin's browser | `opr_admin` session cookie and CSRF token | `201` personal link shown once |
| POST | `/admin/people/{person}/links/{link_id}/withdraw` | Admin's browser | `opr_admin` session cookie and CSRF token | `303` to `/admin`, link withdrawn |
| POST | `/admin/people/{person}/addresses` | Admin's browser | `opr_admin` session cookie and CSRF token | `201` one-time named printer address; fields `printer`, optional `kind` (`monochrome` default or `color`) and required `name` (at most 60 characters, not blank) |
| POST | `/admin/people/{person}/addresses/{address_id}/replace` | Admin's browser | `opr_admin` session cookie and CSRF token | `201` replacement address shown once; keeps name and kind; old address withdrawn at once |
| POST | `/admin/people/{person}/addresses/{address_id}/withdraw` | Admin's browser | `opr_admin` session cookie and CSRF token | `303` to `/admin`, that address withdrawn at once; other addresses stay active |
| POST | `/admin/print-pcs/pair` | Admin browser | Admin session and CSRF | `201` one-time pairing code, expiry and service URL |
| POST | `/admin/print-pcs/{id}/withdraw` | Admin browser | Admin session and CSRF | `303` to `/admin`, paired computer revoked |
| POST | `/print-pc/v1/pair` | Print PC | One-time pairing code in JSON | `200` print PC id, printer id/name and token once |
| POST | `/print-pc/v1/claim` | Print PC | Bearer print PC token | `200` job offer (`job_id`, `printer_id`, `pages`, `copies`, `color`, `duplex`, optional `duplex_binding`, `paper`, `size`, `sha256`) or `204` when none |
| GET | `/print-pc/v1/jobs/{job_id}/file` | Print PC the job was offered to | Bearer print PC token | `200` `application/pdf` bytes |
| GET | `/print-pc/v1/jobs/{job_id}/state` | Print PC the job was offered to | Bearer print PC token | `200` job state (`queued`, `offered`, `printing`, `printed`, `failed`, `unknown`, `expired`) |
| POST | `/print-pc/v1/jobs/{job_id}/report` | Print PC the job was offered to | Bearer print PC token | `200` stored result (`printed`, `failed` or `unknown`, `pages_printed`, `event_pages`, `mismatch`); first report wins |
| POST | `/print-pc/v1/heartbeat` | Print PC | Bearer print PC token | `200` `{"print_pc":"...","ok":true}` |
| GET | `/connected/v1/people` | Connected system | Bearer connected-system token | `200` list of `person` and `company` objects |
| GET | `/connected/v1/printers` | Connected system | Bearer connected-system token | `200` list of printers with `paper`, `color`, `duplex` and `pdf_direct` |
| GET | `/connected/v1/page-counts` | Connected system | Bearer connected-system token | `200` object with `time_zone` (the IANA building time zone used) and `people`, a list of `person`, `pages`, `jobs`, `two_sided_sheets`, `one_sided_sheets`, and `split` buckets by `company`/`printer`/`paper`/`color`/`sides`, each with `pages`, `jobs`, `two_sided_sheets` and `one_sided_sheets`; `days` and `weeks` use the same totals and buckets, with weeks clipped to the requested date range; dates are local to the building time zone and fixed in each job when printed; `409` `conflict` with the not-set message while no zone is set; `400` `bad_request` for bad dates |

### 4.7 Pairing a print computer

An admin can make a one-time pairing code in the **Add a print computer**
section. A code is ten characters displayed as two groups of five. Each
character is selected with `crypto/rand` from digits 2-9 and letters A-Z
excluding I, L and O. The 31-symbol alphabet gives about 49.5 bits of entropy.
Codes are valid for 15 minutes and stored only as SHA-256 hashes in
`pairing.json`. Input accepts lowercase and optional dashes or spaces; the
service uppercases and removes separators before hashing, and rejects other
characters. The admin page shows the code once, its expiry and the service
URL. The print computer exchanges the code for a 128-bit bearer token; only
the token hash is stored in `print_pcs.json`. The print computer, any new
paired printer record and the consumed code hash are committed together in
`print_pcs.json`, so a failed commit leaves neither change durable. Only
paired print computers are stored in full in `print_pcs.json`; config-file
print computers are stored only as their heartbeat version and last-seen time,
merged by id on startup. A config-file print computer removed from the config
file is never resurrected, and a printer removed from the config file is not
rebuilt as a paired printer. If the code
remains in `pairing.json` after a restart, the consumed hash takes precedence;
cleanup of that file is best effort. Unknown, expired and used
codes all return the same `404 not_found` response, with the same status and
body. Attempts are reserved
before verification and limited to 10 per client IP per minute. Inactive IP
entries expire and the in-memory table is bounded. At most 32 pairing codes
may be outstanding at once; making another returns `429` with a plain message.
Pairing codes and tokens are never written to logs.

Withdrawing a paired print computer first commits its revocation, withdrawal
record and any paired printer removal in one atomic write. Waiting jobs for
that printer that have not been reported printed become failed with the detail
`printer removed`; interrupted job saves are retried at startup and when the
admin queue is viewed. The job record is saved before its private file is
deleted. Jobs already reported printed keep their state and page counts.
Paired printer ownership is stored apart from the creating computer: a paired
printer is removed when no paired print computer remains bound to it, and
config-file printers remain.

`POST /print-pc/v1/pair` has no bearer authentication. A new printer request
uses this shape:

```json
{"code":"<one-time code>","version":"1.0.0","queue":"Front office","printer_name":"Front office","color":false}
```

The service creates a printer and binds the print computer to it. When the
admin selected an existing printer, the printer fields in the request are
ignored. When the admin did not select an existing printer, `printer_name`
must be 1 to 60 characters (`utf8.RuneCountInString`), with no outer spaces,
no tabs or newlines, and only letters, digits, the space character and
`-_.()/&`. Go's standard library has no Unicode normalisation, so combining
marks (Unicode categories Mn, Mc, Me) are refused: decomposed names and names
in scripts that need combining marks, such as Thai and Hindi, are refused, and
accepted names are not guaranteed to be in one canonical form. A missing or
empty name gets `400` with `A printer name is required.`; a name that is not
allowed gets `400` with a plain message that the printer name was refused and
lists the allowed characters; a queue name over 120 characters gets `400` with
its own plain message. A new printer name must also differ, ignoring case,
from every existing printer name in the space (config printers and paired
printers); a duplicate gets `400` with `A printer with this name already
exists.` None of these `400` answers makes a printer or uses the pairing code,
so the same code can be tried again. `version` is validated like the heartbeat
version. A successful response contains `print_pc_id`, `printer_id`,
`printer_name` and the raw `token` once. The command `print-pc -pair -service
<url> -code <code> -config <path>` stores the result in the local config and is
run from an elevated prompt (a prompt with administrator rights). The config
folder must be inside `C:\Program Files\Open Print Room` or `%ProgramData%\Open
Print Room`; a config folder elsewhere is refused with a plain message before
anything is locked or sent. Pairing creates the config folder if it is missing
and locks it so only SYSTEM and Administrators can access it; if the lock fails
and pairing created the folder and it is empty, the folder is removed. It then
checks the folder rule (not a link, owner SYSTEM or Administrators) on the
config folder and the config file before it sends the pairing code; a config
folder that fails the rule is refused with a plain message and no code is sent.
An existing config file is trusted, including its `ca_file`, only when the file
is a regular file inside that folder, is not a link and is owned by SYSTEM or
Administrators; a config file that is a link or fails the rule is ignored,
pairing prints one line with the ignored config path, and the new config
replaces it. When the service answers `400`, it reports a refused printer name
with the allowed characters and the `-name` hint (or includes a different
service message) and says the pairing code was not used and is still good. A new
config gets `temp_dir` set to the `tmp` folder next to the config file, so the
install folder rule accepts it. Pairing checks that the config folder can be
written before it sends the code, so an unwritable folder never uses the code.
Its HTTP client refuses redirects to another host or to a non-HTTPS address.
Paired computers can be withdrawn in the admin page; config-file computers are
listed as read-only.

On the print PC, install and uninstall only touch `C:\Program Files\Open Print
Room` and `%ProgramData%\Open Print Room`. Before reading the config, changing
rights or removing anything, they refuse a link (junction, symlink or mount
point) or a path owned by an account other than SYSTEM or Administrators,
anywhere in those trees. `winspool.drv` is loaded only from the Windows system
folder (System32) reported by `GetSystemDirectoryW`, never from an environment
variable; if Windows cannot report the folder the load fails closed.
`print-pc -uninstall-all` asks first, then removes the service and restores the
event log, removes the data folder, removes every program file except the
running executable, renames the running executable inside the program folder
to `old-<16 lowercase hex characters>.exe` (Windows allows renaming a running
executable in place), and asks Windows to delete that renamed file at the next
restart with `MoveFileExW` and `MOVEFILE_DELAY_UNTIL_REBOOT` (0x4); nothing
else is planned for deletion. The clock for the remaining steps starts after
the confirmation and has a 120 second limit. It removes the Installed apps
entry (`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\OpenPrintRoom`,
display name and publisher `Open Print Room`) last. The program folder stays
behind after the restart: only the renamed `old-<16 hex>.exe` file is deleted
at the restart, and an empty program folder stays for good unless a later
uninstall that is not running from inside it removes the folder. A new install
before the restart writes a fresh `print-pc.exe` and is never touched by the
planned delete. A later install removes leftover `old-<16 hex digits>.exe`
regular files directly in the program folder (names are generated in lowercase
and the match ignores case), skipping directories and links; failing to remove
one does not undo a working install. Any error is shown in a window and
returned; a failure at any step keeps the Installed apps entry. If a step
fails after the running executable was renamed, the renamed file is renamed
back to `print-pc.exe` so the Installed apps entry still works; if that restore
fails, the error says the program file could not be restored. On success
`-uninstall-all` prints `Removed.` and exits 0.

Heartbeats carry the program `version`. The admin page shows each computer's
printer name, its label when set, its version and last-seen time in the
building time zone. A computer is `behind`
when its numeric version is less than the service's `latestPrintPCVersion`.
Heartbeat version and last-seen state is written to disk no more than once
per minute.
