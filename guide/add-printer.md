# Add the printer

This guide is the text behind the "Add the printer" page. The page is served at
`GET /print/<token>` for an active personal printer address, and the same page
(with the new address shown once) is shown to the admin after making or
replacing an address. A member reaches it by opening their personal address
link in a browser. The admin page links to it from the address-shown page.

Samples use Harbour House and the placeholder service address
`https://print.example`. A real personal address looks like
`https://print.example/print/<token>`.

## What the page shows

- The printer display name. For a configured printer named `Front office`, a
  B&W address shows `Front office` and a color address shows
  `Front office color`.
- The address name the admin gave it, for example `Office laptop`. An address
  made before names existed is shown as `Printer address`.
- The kind, `B&W` or `color`. A B&W address prints black and white only. A
  color address offers color and black and white, and is only made for a
  printer that supports color.
- The personal IPP address, `https://print.example/print/<token>`.
- A **Copy address** button. It copies the address shown on the page in the
  browser. The copy script reads the address text from the page; the token is
  not inside the script, and copying makes no request and adds nothing to a
  referrer. The page sends `Cache-Control: no-store` and
  `Referrer-Policy: no-referrer`, and the token is never logged.
- A simple diagram of the three steps: copy the address, add the printer on
  the computer, then print. The diagram is our own drawing, not a screenshot.

Real device screenshots can be added later from a real-device test if wanted;
none are shown here.

## Windows 10 and 11

1. Open PowerShell and run:

   ```powershell
   Add-Printer -IppURL "https://print.example/print/<token>"
   ```

   The printer appears under its display name (`Front office` or
   `Front office color`) with the built-in Microsoft IPP Class Driver. Nothing
   is downloaded.
2. Or open Settings > Bluetooth & devices > Printers & scanners (Windows 11)
   or Settings > Devices > Printers & scanners (Windows 10), choose Add device
   (or Add a printer or scanner), then Add manually and enter this address with
   device type IPP.
3. To print from Word or another program, choose File > Print (Ctrl+P) and
   pick the printer name shown on the page.
4. Choose copies, color or black and white, paper size and one-sided or
   two-sided printing in the print dialog. A B&W address prints black and
   white only. A color address also offers black and white. Two-sided choices
   are long edge or short edge when the printer supports two-sided printing.
5. If the address stops working, the admin withdrew or replaced it. Ask the
   admin for a new address, remove the old printer in Settings > Printers &
   scanners, and add the new address with the steps above.

The `Add-Printer -IppURL` command and the Microsoft IPP Class Driver behaviour
were confirmed in a real Windows test. The Settings route and the print dialog
options follow the Windows built-in IPP support.

## Mac

1. Open System Settings > Printers & Scanners and click Add Printer, Scanner,
   or Fax.
2. Choose IPP/AirPrint in the Add Printer window and enter this personal
   address where the window asks for the printer address. Use the built-in
   driver; nothing is downloaded.
3. Click Add. The printer appears with the name shown on the page (`Front
   office` or `Front office color`).
4. To print, press Command+P in any app and choose the printer. Copies, color
   or black and white, paper size and one-sided or two-sided printing come from
   the print dialog.
5. If the address stops working, ask the admin for a new address, remove the
   old printer in Printers & Scanners, and add the new address with the steps
   above.

The Mac route and the IPP/AirPrint choice follow the CTO device test notes.
The exact labels in the Add Printer window can differ between macOS versions.

## iPhone and iPad

iPhone and iPad use AirPrint, which finds printers on the same Wi-Fi network.
iOS and iPadOS do not have a field for typing an IPP address, so this personal
address cannot be added on an iPhone or iPad. To print from an iPhone or iPad,
open the print page in the browser instead.

1. Make sure the printer supports AirPrint and that the iPhone or iPad is on
   the same Wi-Fi network.
2. Open the app you want to print from, tap the Share or Actions button, scroll
   down and tap Print.
3. Tap No Printer Selected and choose an AirPrint-enabled printer, choose
   copies or other options, and tap Print.

These steps follow Apple's support page "Use AirPrint to print from your iPhone or iPad": <https://support.apple.com/en-us/109349>.

## Withdraw and replace

The admin page lists every address with its name, kind, created date and last
used time when known. Each active address has its own **Replace** and
**Withdraw** buttons, and Withdraw asks for confirmation.

- **Replace** makes a new address with the same name and kind, shows the new
  token once, and withdraws the old address. The old token stops working at
  once.
- **Withdraw** stops that one address at once and leaves the person's other
  addresses working. A withdrawn address gets the same answer as an unknown
  address: IPP `client-error-not-authorized` (`0x0403`) and `404` on the
  browser page.
- Jobs already accepted from a withdrawn or replaced address and their page
  counts are kept.

A person may have several active addresses for the same printer and kind, one
per computer, each with its own name.
