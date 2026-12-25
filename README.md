# Open Print Room

Shared printers for shared offices. People print from a Mac, a Windows PC or a phone to the printer you already have.

**Status: being planned. Nothing here is ready to use, and nothing has printed on a real printer yet.**

## What it will be

| Folder | What it is |
|---|---|
| `print-pc` | A small program on the Windows PC beside the printer |
| `service` | The print service, with one settings page. You run it on a small server |
| `add-a-printer` | The small files that add the printer to a Mac or a Windows PC |
| `guide` | The connection guide: every message the service and a connected system may exchange |
| `pretend-system` | A small stand-in for a connected system, so anyone can test |

It works on its own with a simple list of people and printers, or connects to your own software.

## Privacy

Files are encrypted on the way and deleted once printed. A connected system never gets the file. The print service gets a number for each person from a connected system, never a name or email.

## Licence

Apache 2.0. Copyright 2026 NZWE, Inc. The licence covers the code, not the names or logos of any company that uses it.
