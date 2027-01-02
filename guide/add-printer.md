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
  `Front office color`. Characters that XML 1.0 does not allow in text
  (control characters and invalid UTF-8) are dropped from the display name
  shown on the page. For the Windows script and the Apple profile, a display
  name with any Unicode control character or line/paragraph separator
  (U+2028, U+2029) is refused with a plain `500` and neither file is made,
  rather than silently dropping the characters; other XML-illegal characters
  and invalid UTF-8 are dropped.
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
- Two download links made on request for this address: **Download Windows
  script** (`https://print.example/print/<token>/windows-script.ps1`) and
  **Download Apple profile (Mac, iPhone, iPad)**
  (`https://print.example/print/<token>/apple-profile.mobileconfig`). Both
  files contain the personal address, so treat the file like a password and do
  not share it. If a computer is lost, ask the admin to withdraw that address;
  the file then stops working. The service makes each file in memory, sends it
  with `Cache-Control: no-store` as an attachment, and never writes, caches or
  logs it. The service refuses to start when its public address is not https
  with a host or contains a path (only the scheme and host are allowed). If the
  printer display name has a control character or line/paragraph separator,
  both downloads answer a plain `500` and make nothing. The profile identifiers
  and UUIDs are derived from the address record id, so the same address always
  makes the same profile and a different address makes a different one.
  On Windows, everyone who uses this computer can print with it and the pages are counted for you; on a shared computer use the web page.

Real device screenshots can be added later from a real-device test if wanted;
none are shown here.

## Windows 10 and 11

1. Click **Download Windows script**, right-click the downloaded
   `open-print-room-printer.ps1` file and choose **Run with PowerShell**. The
   script runs `Add-Printer -IppURL` with this personal address and the printer
   name shown on the page.
   On Windows, everyone who uses this computer can print with it and the pages are counted for you; on a shared computer use the web page.
   The command shown on the page
   is quoted with the same PowerShell single-quote function as the script and
   then HTML-escaped, so copying it is safe for any printer name. A non-admin
   account can add the printer where Windows policy allows it; if policy
   refuses the script, use the manual steps below.
2. Or open PowerShell and run:

   ```powershell
   Add-Printer -IppURL "https://print.example/print/<token>"
   ```

   The printer appears under its display name (`Front office` or
   `Front office color`) with the built-in Microsoft IPP Class Driver. Nothing
   is downloaded.
3. Or open Settings > Bluetooth & devices > Printers & scanners (Windows 11)
   or Settings > Devices > Printers & scanners (Windows 10), choose Add device
   (or Add a printer or scanner), then Add manually and enter this address with
   device type IPP.
4. To print from Word or another program, choose File > Print (Ctrl+P) and
   pick the printer name shown on the page.
5. Choose copies, color or black and white, paper size and one-sided or
   two-sided printing in the print dialog. A B&W address prints black and
   white only. A color address also offers black and white. Two-sided choices
   are long edge or short edge when the printer supports two-sided printing.
6. If the address stops working, the admin withdrew or replaced it. Ask the
   admin for a new address, remove the old printer in Settings > Printers &
   scanners, and add the new address with the steps above.

The `Add-Printer -IppURL` command and the Microsoft IPP Class Driver behaviour
were confirmed in a real Windows test, and the `-IppURL` parameter is
documented on Microsoft Learn. The script starts with a UTF-8 byte order mark,
quotes every value as a PowerShell single-quoted string and doubles every
single-quote character (U+0027, U+2018, U+2019, U+201A and U+201B), so a
printer name cannot add a command. It leaves an existing printer with the same
name untouched, says that nothing was changed and that an old printer should
be removed in Settings and the script run again, adds the printer inside
try/catch, prints the result and waits for a key before closing. The Settings
route and the print dialog options follow the Windows built-in IPP support.

On Windows, the built-in Microsoft IPP Class Driver did not check the server
certificate in our real test: a self-signed certificate that was not trusted
on that PC was accepted and printed to. A self-signed or untrusted certificate
therefore does not protect the personal address against someone in the middle
on Windows. Use a publicly trusted certificate and a trusted network.

## Mac

1. If an older profile for this printer is installed, remove it first in
   System Settings > General > Device Management: select the old profile and
   click Remove.
2. Click **Download Apple profile (Mac, iPhone, iPad)**, open the downloaded
   file, and install it in System Settings > General > Device Management. The
   profile is unsigned and adds the printer with the name shown on the page
   (`Front office` or `Front office color`) for this personal address.
3. Or open System Settings > Printers & Scanners and click Add Printer, Scanner,
   or Fax.
4. Choose IPP/AirPrint in the Add Printer window and enter this personal
   address where the window asks for the printer address. Use the built-in
   driver; nothing is downloaded.
5. Click Add. The printer appears with the name shown on the page (`Front
   office` or `Front office color`).
6. To print, press Command+P in any app and choose the printer. Copies, color
   or black and white, paper size and one-sided or two-sided printing come from
   the print dialog.
7. If the address stops working, ask the admin for a new address, remove the
   old printer in Printers & Scanners, and add the new address with the steps
   above or download a new Apple profile.

The Mac route and the IPP/AirPrint choice follow the CTO device test notes.
The exact labels in the Add Printer window can differ between macOS versions.
The Apple profile is an unsigned XML property list with a `com.apple.airprint`
payload; the payload keys follow Apple's Device Management schema at
<https://developer.apple.com/documentation/devicemanagement/airprint> and
<https://developer.apple.com/documentation/devicemanagement/airprint/airprintitem>.
Every text value is XML-escaped after XML-illegal characters are dropped, so
the profile is always well-formed XML.

## iPhone and iPad

iPhone and iPad use AirPrint. iOS and iPadOS do not have a field for typing an
IPP address, so add this personal address with the Apple profile.

1. If an older profile for this printer is installed, remove it first in
   Settings > General > VPN & Device Management: select the old profile and
   tap Remove Profile.
2. Click **Download Apple profile (Mac, iPhone, iPad)** on the iPhone or iPad
   and open the downloaded profile.
3. Open Settings > Profile Downloaded and tap Install.
4. Open the app you want to print from, tap the Share or Actions button, scroll
   down and tap Print.
5. Choose the printer shown on the page and tap Print.

If the address stops working, ask the admin for a new address and download a
new Apple profile.

Profile install and removal steps follow Apple's iPhone User Guide page
"Install or remove configuration profiles on iPhone":
<https://support.apple.com/guide/iphone/install-or-remove-configuration-profiles-iph6c493b19/ios>.
Printing steps follow Apple's support page
"Use AirPrint to print from your iPhone or iPad":
<https://support.apple.com/en-us/109349>.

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
  browser page. A downloaded Windows script or Apple profile for that address
  stops working as well; withdraw the address when a computer is lost.
- Jobs already accepted from a withdrawn or replaced address and their page
  counts are kept.

A person may have several active addresses for the same printer and kind, one
per computer, each with its own name.
