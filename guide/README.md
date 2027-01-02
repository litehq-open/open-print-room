# Open Print Room connection guide

This folder is the contract between the print service, the print PC, a connected system and the member's browser. It is written before the code so that every side is built from the same words. This folder is markdown only.

## Who talks to whom

| Who | What it is | How it reaches the service |
|---|---|---|
| Print PC | the Windows PC beside the printer | outbound HTTPS only, never listens |
| Connected system | the office software that knows who may print | HTTPS to `/connected/v1/...` |
| Member | the person printing, in a browser | HTTPS pages at `/`, `/enter`, `/jobs` |
| IPP client | a phone, computer or other IPP client | HTTPS IPP at `/print/{token}` |
| Admin | the person who runs the service, in a browser | HTTPS pages at `/admin/...` |

The service never calls the print PC or the connected system. The print PC makes the calls, so nothing outside needs a way into the building.

## The rules in one place

- HTTPS only, certificate checking on.
- One bearer token per print PC and one per connected system. Stored hashed at rest, compared in constant time, never in a URL, never in a log.
- A file is private: the service never logs its name or its contents. The file is deleted once it has printed, failed for good or run out of time.
- Never print twice: after a lost connection the print PC asks the service what happened before doing anything else. Only the member's "print again" makes a new job id.
- PDF up to 50 MB. A locked or unreadable PDF is refused at upload in plain words.
- A member can also print through a personal IPP address made in the admin page. The address is shown once and can be replaced or withdrawn.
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

An IPP client sends jobs directly to its personal printer address. The supported IPP operations, job rules and printer attributes are in [protocol.md](protocol.md#35-ipp-personal-printer-address).

## How a job runs

1. The member uploads a PDF with options at `POST /jobs`. The service counts the pages at once and shows pages and total pages = pages x copies.
2. The job is `queued` for the printer the member chose.
3. The print PC for that printer long-polls `POST /print-pc/v1/claim`. The job is offered to one print PC only.
4. The print PC downloads the PDF at `GET /print-pc/v1/jobs/{job_id}/file`, prints it, and reports at `POST /print-pc/v1/jobs/{job_id}/report`.
5. If the connection is lost, the print PC asks `GET /print-pc/v1/jobs/{job_id}/state` before doing anything else. If it cannot tell whether the page came out, it reports `unknown` and never prints again by itself. The member sees "We are not sure this printed. Please look at the printer." and may press print again, which makes a new job id.

## Installing the print PC

The simplest way is `OpenPrintRoom-Setup.exe` from the CI `print-pc-windows-amd64` artifact. Its Windows manifest asks for administrator rights, and the CI log prints its SHA-256 next to `print-pc.exe`'s. Double-click it and it opens a small local page on `127.0.0.1` in the default browser with five steps:

1. **Service and pairing code.** Enter the service address and a one-time pairing code from the admin page. The code lasts 15 minutes and works once; a wrong or expired code shows a plain message and the page lets the person try again.
2. **Printer.** The page lists the printers installed on this computer, and the person picks one, gives the name people see in the service and says whether it prints color. The pairing exchange sends all of this with the code.
3. **Install.** Setup writes `print-pc.json` into the locked data folder (`%ProgramData%\Open Print Room`) and runs the same install steps as `print-pc.exe -install`: the program goes under `C:\Program Files\Open Print Room`, both folders are locked to SYSTEM and Administrators, the Windows service starts automatically and restarts after a crash, and the PrintService operational log is enabled with its prior state recorded.
4. **Test page.** Setup prints one test page with a one-page PDF sent directly to the chosen queue through the spooler, using the same driver-version data type rule (`RAW` for version 3, `XPS_PASS` for version 4) as a normal job. It goes straight to the spooler because no job exists in the service yet, so this checks the queue and spooler before anyone prints. A second request for the test page after it succeeded shows the done page and does not print again.
5. **Done.** The page shows the printer name and the service link, with how to add the printer on a phone or PC, and a Close button. Closing the page exits setup.

The setup page listens only on `127.0.0.1` and accepts form posts only from its own origin and host with a random per-run token in a hidden `csrf` field; requests from another page or tab, or with a missing or foreign `Origin`, are refused.

The setup file is the same program as `print-pc.exe`. It copies itself into the program folder as `print-pc.exe`, so the installed program handles uninstall and no setup temporary files are needed later. Settings > Installed apps shows **Open Print Room** with the program version and the publisher text **Open Print Room**. Its Uninstall first asks for confirmation, then runs the installed program with `-uninstall-all`, which removes the service, the Installed apps entry, the settings and logs in the data folder and the program files, and finally removes itself. Uninstall waits for the service to reach `STOPPED` before removing any files, and the self-delete retries a bounded number of times until the program file is gone; if program files still remain, uninstall reports a plain error.

Running setup a second time is safe: it detects an existing config file, program, service or Installed apps entry and offers **Repair** (reinstalls the service and Installed apps entry with the existing config, without pairing again) or **Uninstall**, instead of making a second service or config.

The manual route is also supported. Place the executable in `C:\Program Files\Open Print Room` and run `print-pc.exe -install -config <path>` from an elevated prompt. Install only changes files inside `C:\Program Files\Open Print Room` and `%ProgramData%\Open Print Room`, so the config file, `temp_dir` and `journal_path` must be inside one of those folders; the default config and data folder is `%ProgramData%\Open Print Room`, and a path elsewhere is refused before anything is changed. On success it prints `Installed and running.` The command registers and starts the Windows service; when the service already exists it copies the new executable next to the old one, stops the service, swaps the files, starts the service, and removes the old executable only after the service is running, putting the old executable and service back if the start fails. A failed first install says the new service was removed. It protects the program and data folders for SYSTEM and Administrators, and enables the PrintService operational event log while recording whether it was already enabled. Run `print-pc.exe -uninstall` to stop and remove the service and restore the event log to its prior enabled state; on success it prints `Removed. Settings and logs stay in the data folder.` If the service cannot be removed, uninstall stops with an error and leaves the saved log state in place. Startup does not change the event log.

To pair a print computer, run `print-pc.exe -pair -service <url> -code <code> -config <path>` with a one-time code from the admin page. When `-queue` is omitted, pairing uses the queue already in the config before it sends the request. Pairing checks that the config folder can be written before it sends the code, so a code is never used when the config cannot be saved. A new config gets `temp_dir` set to the `tmp` folder next to the config file, which the install folder rule accepts; existing config values are kept unless pairing replaces them. After the config is saved, pairing restarts the print-pc service when it is installed and says so; when the service is not installed yet it says to run `print-pc.exe -install`, and if a restart fails it says to restart the service by hand.

On this route `event_pages` is always `null`: Windows reports one page for every job passed through the print PC. The reported count is PDF pages multiplied by copies and event data is never used for a check.

## Files in this folder

- `README.md` (this file): who talks to whom, the rules in short, and the sample names.
- `protocol.md`: every message, its exact shape, the pairing flow, states, admin actions and summary table.

`protocol.md` is the contract for the code. If the code and the guide disagree, the guide is fixed first.
