# Open Print Room connection guide

This folder is the contract between the print service, the print PC, a connected system and the member's browser. It is written before the code so that every side is built from the same words. This folder is markdown only.

## Who talks to whom

| Who | What it is | How it reaches the service |
|---|---|---|
| Print PC | the Windows PC beside the printer | outbound HTTPS only, never listens |
| Connected system | the office software that knows who may print | HTTPS to `/connected/v1/...` |
| Member | the person printing, in a browser | HTTPS pages at `/`, `/enter`, `/jobs` and `/print/{token}` |
| IPP client | a phone, computer or other IPP client | HTTPS IPP at `/print/{token}` |
| Admin | the person who runs the service, in a browser | HTTPS pages at `/admin/...` |

The service never calls the print PC or the connected system. The print PC makes the calls, so nothing outside needs a way into the building.

## The rules in one place

- HTTPS only, certificate checking on.
- One bearer token per print PC and one per connected system. Stored hashed at rest, compared in constant time, never in a URL, never in a log.
- A file is private: the service never logs its name or its contents. The file is deleted once it has printed, failed for good or run out of time.
- Never print twice: after a lost connection the print PC asks the service what happened before doing anything else. Only the member's "print again" makes a new job id.
- PDF up to 50 MB. A locked or unreadable PDF is refused at upload in plain words.
- A member can also print through a personal IPP address made in the admin page. Several active addresses per person, printer and kind are allowed, each with its own name. Every address is shown once; replace and withdraw work per address, and withdrawing one leaves the others working. The address page at `GET /print/{token}` has a Copy address button, two on-request downloads (a Windows PowerShell script and an unsigned Apple configuration profile, made in memory and never stored or logged) and steps for Windows, Mac and iPhone/iPad ([add-printer.md](add-printer.md)). Both files contain the private address and stop working when the address is withdrawn.
- Errors use `{"error":{"code":"...","message":"..."}}` with plain-word messages.
- Every API path carries the `v1` prefix.
- People may have a company value. Printed-job counts retain the company and printer from the accepted job and report page and sheet totals by day and month-bounded week.

## Sample names

Samples use Harbour House:

| Sample | Meaning |
|---|---|
| `member-001` | a person number, never a name or email |
| `harbour-front` | a printer id: A4 and A3, color, duplex, takes PDF directly |
| `harbour-copy` | a printer id: A4, mono, single-sided, takes PDF directly |
| `harbour-legacy` | a printer id that does not take PDF directly (`pdf_direct` false) |
| `harbour-front-pc` | a print PC id |
| `https://prints.harbour-house.example` | the service address in samples (a reserved `.example` name, not a real host) |

## How a member gets in

There are two ways in, both through `POST /enter` with the credential in the form field `pass`:

1. **Signed pass** from a connected system. The connected system signs a short pass (5 minutes, single use) and opens the print page with it.
2. **Personal link** in standalone mode. The admin makes a link per person; it can be reused until the admin withdraws it.

Either way the service sets a member session cookie and sends the member to `GET /`. A pass is never accepted from a URL.

An IPP client sends jobs directly to its personal printer address. The supported IPP operations, job rules and printer attributes are in [protocol.md](protocol.md#35-ipp-personal-printer-address). The service does not claim the IPP Everywhere profile in full; protocol.md lists what it supports and the known gaps.

## How a job runs

1. The member uploads a PDF with options at `POST /jobs`. The service counts the pages at once and shows pages and total pages = pages x copies.
2. The job is `queued` for the printer the member chose.
3. The print PC for that printer long-polls `POST /print-pc/v1/claim`. The job is offered to one print PC only.
4. The print PC downloads the PDF at `GET /print-pc/v1/jobs/{job_id}/file`, prints it, and reports at `POST /print-pc/v1/jobs/{job_id}/report`.
5. If the connection is lost, the print PC asks `GET /print-pc/v1/jobs/{job_id}/state` before doing anything else. If it cannot tell whether the page came out, it reports `unknown` and never prints again by itself. The member sees "We are not sure this printed. Please look at the printer." and may press print again, which makes a new job id.

## Installing the print PC

The simplest way is `OpenPrintRoom-Setup.exe` from the CI `print-pc-windows-amd64` artifact. The CI Windows build embeds an administrator rights manifest (`requireAdministrator`) in both `OpenPrintRoom-Setup.exe` and `print-pc.exe`, checks both before publishing, and prints and uploads a SHA-256 file for each next to the programs. Double-click `OpenPrintRoom-Setup.exe` (or run `print-pc.exe -setup`) and it opens a small local setup page on `127.0.0.1` in the default browser with five steps:

1. **Service and pairing code.** Enter the service address and a one-time pairing code from the admin page. The code lasts 15 minutes and works once; a wrong or expired code shows a plain message and the page lets the person try again. Pairing uses the same rules as `-pair`: before the code is sent it checks and locks the config folder, applies the folder and config file rules, ignores a config file it did not write itself, and on a `400` from the service shows the same message as `-pair` (the code was not used and is still good) and keeps the code on the page.
2. **Printer.** The page lists the printers installed on this computer, and the person picks one, gives the name people see in the service and says whether it prints color. The name uses the same rules as the service: letters, digits, space and `-_.()/&`, at most 60 characters. The pairing exchange sends all of this with the code.
3. **Install.** Setup writes `print-pc.json` into the locked data folder (`%ProgramData%\Open Print Room`) and runs the same install steps as `print-pc.exe -install`: the program goes under `C:\Program Files\Open Print Room`, both folders are locked to SYSTEM and Administrators, the Windows service is registered to start automatically, and the PrintService operational log is enabled with its prior state recorded. Before the Installed apps entry is registered, setup reads the installed `print-pc.exe` and checks that it has the administrator rights manifest. Settings > Installed apps shows **Open Print Room** with the program version and publisher text **Open Print Room**; its Uninstall runs `print-pc.exe -uninstall-all`.
4. **Test page.** Setup prints one test page with a one-page PDF sent directly to the chosen queue through the spooler, using the same driver-version data type rule (`RAW` for version 3, `XPS_PASS` for version 4) as a normal job. It goes straight to the spooler because no job exists in the service yet, so this checks the queue and spooler before anyone prints. A second request for the test page after it succeeded shows the done page and does not print again.
5. **Done.** The page shows the printer name and the service link, with how to add the printer on a phone or PC, and a Close button. Closing the page exits setup.

The setup page listens only on `127.0.0.1`. Its opening address carries a random one-time secret in `/?s=...`; setup writes that address into a private `setup.url` Internet shortcut in `%LOCALAPPDATA%\Open Print Room`, readable only by the signed-in user, SYSTEM and Administrators, and starts the browser by asking `explorer.exe` in the Windows system folder to open the shortcut, so the browser runs as the signed-in user and the secret is never on a command line. The first request with the right secret swaps it for an `HttpOnly`, `SameSite=Strict`, `Path=/` cookie (not `Secure`, because the loopback address is plain HTTP) and deletes the shortcut file; the secret is compared in constant time and is never logged or shown in a page. Every later request, including `GET`, needs that cookie; anything else gets a plain `403` that reveals nothing. Form posts must also come from the page's own host and exact `Origin`. Every response sends `Content-Security-Policy` with `frame-ancestors 'none'`, `X-Frame-Options: DENY`, `Cache-Control: no-store`, `X-Content-Type-Options: nosniff` and `Referrer-Policy: no-referrer`, and all values are HTML-escaped. Without a click for 15 minutes the server closes the listener and setup exits; a click resets the timer. A single-instance lock (a named mutex on Windows, an exclusive lock file elsewhere) makes a second setup run refuse to start with "setup is already open". Setup mode is chosen when the executable name starts with `OpenPrintRoom-Setup` (ignoring case and a browser-added ` (n)` suffix), or with `-setup`.

Running setup a second time is safe: it detects an existing config file, program, service or Installed apps entry and offers **Repair** (re-runs the install steps, the administrator manifest check and the Installed apps entry with the existing config, without pairing again) or **Uninstall**, instead of making a second service or config. Uninstall first asks for confirmation, then runs the same uninstall steps as `print-pc.exe -uninstall-all`, so it never needs the original setup temporary files. The setup page always shows the real current step: once a step is finished, posting an earlier step returns the current step and does not pair or install again, and a double click or refresh does not repeat pairing or installation.

The manual route is also supported. Copy the executable into `C:\Program Files\Open Print Room` and run `print-pc.exe -install -config <path>` from an elevated prompt. Moving the executable there would keep the person as its owner, and install refuses a folder or file not owned by SYSTEM or Administrators, so copy it instead. Install only changes files inside `C:\Program Files\Open Print Room` and `%ProgramData%\Open Print Room`, so the config file, `temp_dir` and `journal_path` must be inside one of those folders; the default config and data folder is `%ProgramData%\Open Print Room`, and a path elsewhere is refused before anything is changed. Before install reads the config or changes anything, and before uninstall removes anything, both folders and everything under them (the config file, logs, tmp, journal and install-state file) are checked: a folder or file that is a link (junction, symlink or mount point) or is owned by an account other than SYSTEM or Administrators is refused with a plain message and nothing is changed. The `icacls` permission calls do not follow links. The command registers and starts the Windows service; when the service already exists it copies the new executable next to the old one, stops the service, swaps the files, starts the service, and removes the old executable only after the service is running, putting the old executable and service back if the start fails. It protects the program and data folders for SYSTEM and Administrators, and enables the PrintService operational event log while recording whether it was already enabled. Run `print-pc.exe -uninstall` to stop and remove the service and restore the event log to its prior enabled state; if the service cannot be removed, uninstall stops with an error and leaves the saved log state in place. Startup does not change the event log.

The `-uninstall-all` command asks for confirmation first, then removes the service and restores the event log, removes the data folder, removes every program file except the running executable, renames the running executable inside the program folder to `old-<16 lowercase hex characters>.exe` and asks Windows to delete that renamed file at the next restart (`MoveFileExW` with `MOVEFILE_DELAY_UNTIL_REBOOT`). The clock for the remaining steps starts after the confirmation and has a 120 second limit. It removes the Installed apps registry entry last. The program folder stays behind after the restart: only the renamed `old-<16 hex>.exe` file is deleted at the restart, and an empty program folder stays for good unless a later uninstall that is not running from inside it removes the folder. A new install before the restart writes a fresh `print-pc.exe` and is never touched by the planned delete. A later install removes leftover `old-<16 hex digits>.exe` regular files directly in the program folder (names are generated in lowercase and the match ignores case), skipping directories and links; failing to remove one does not undo a working install. If any step fails, the command reports which step failed, shows the error in a window and keeps the Installed apps entry. If a step fails after the running executable was renamed, it renames the file back to `print-pc.exe` so the Installed apps entry still works; if that restore fails, the error says the program file could not be restored. On success it prints `Removed.` and exits 0.

To pair a print computer, run `print-pc.exe -pair -service <url> -code <code> -config <path>` from an elevated prompt (a prompt with administrator rights) with a one-time code from the admin page. The config folder must be inside `C:\Program Files\Open Print Room` or `%ProgramData%\Open Print Room`; a config folder elsewhere is refused with a plain message before anything is locked or sent. Pairing creates the config folder if it is missing and locks it so only SYSTEM and Administrators can access it; if the lock fails and pairing created the folder and it is empty, the folder is removed so a later attempt as administrator is not blocked. It then checks the same folder rule as install (not a link, owner SYSTEM or Administrators) on the config folder and the config file before it sends the pairing code; a config folder that fails the rule is refused with a plain message and the code is never sent. An existing config file is trusted only when it passes the rule (regular file, not a link, owner SYSTEM or Administrators, inside the locked folder). A config it did not write itself or one that fails the rule is ignored and replaced, and pairing prints one line with the ignored config path, so a planted CA cannot intercept the pairing token. A new config gets `temp_dir` set to the `tmp` folder next to the config file, which the install folder rule accepts; existing config values are kept unless pairing replaces them.

On this route `event_pages` is always `null`: Windows reports one page for every job passed through the print PC. The reported count is PDF pages multiplied by copies and event data is never used for a check.

## Files in this folder

- `README.md` (this file): who talks to whom, the rules in short, and the sample names.
- `add-printer.md`: the text of the "Add the printer" page and the steps for Windows, Mac and iPhone/iPad.
- `protocol.md`: every message, its exact shape, the pairing flow, states, admin actions and summary table.

`protocol.md` is the contract for the code. If the code and the guide disagree, the guide is fixed first.
