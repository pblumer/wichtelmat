# Wichtelmat

Web-Anwendung zum Organisieren von Wichtel-Aktionen: Aktion anlegen, Wichtel
per E-Mail einladen, Ausnahmen festlegen, auslosen. Jede Person erfährt per
E-Mail und über ihren persönlichen Link, wen sie beschenkt. Der Oberwichtel
sieht nur das eigene Ergebnis.

Go, SQLite, serverseitig gerenderte Seiten. Eine Binärdatei, eine
Datenbankdatei, keine Werbung, kein Tracking, keine Inhalte von Drittservern.

## Funktionen

- Oberwichtel-Konto mit E-Mail-Adresse und Kennwort, mehrere Aktionen pro Konto
- Rahmendaten: Titel, Datum, maximaler Geschenkwert, eigener Einladungstext
- Optionen: Wunschzettel, Postanschrift (Wichteln per Post), E-Mail bei Zu- und Absagen
- Einladung per E-Mail mit persönlichem Link; Wichtel brauchen kein Konto
- Link zur Selbstanmeldung; die Teilnahme wird über die Einladungs-Mail bestätigt
- Ausnahmen: Paare, die sich gegenseitig nicht ziehen; mehrere pro Wichtel
- Auslosung ab drei bestätigten Wichteln, auch mit ungerader Anzahl
- Wunschzettel und Anschrift nach der Auslosung änderbar; wer beschenkt, wird informiert
- Einladung und Ergebnis erneut senden, ohne dass der Oberwichtel den Inhalt sieht
- Kennwort zurücksetzen, Konto und Aktionen löschen
- Schutz vor Missbrauch: Bestätigung der E-Mail-Adresse vor dem ersten Versand,
  Tageskontingente für E-Mails, Sperr- und Meldelink in jeder Einladung
- Betreiberoberfläche unter `/admin`: Kennzahlen, Konten, Postausgang,
  Warnungen, Notschalter und ein Protokoll der Eingriffe
- Automatische Löschung: 30 Tage nach Auslosung (frühestens 30 Tage nach dem
  Aktionsdatum), bzw. nach 120 Tagen ohne Aktivität

## Starten

Lokal, ohne Mailserver (E-Mails erscheinen im Protokoll):

```bash
go run ./cmd/wichtelmat
```

Danach ist die Anwendung unter http://localhost:8080 erreichbar.

Mit Docker:

```bash
docker build -t wichtelmat .
```

```bash
docker run -d --name wichtelmat -p 8080:8080 -v wichtelmat-data:/data \
  -e BASE_URL=https://wichteln.example.org \
  -e SMTP_HOST=smtp.example.org -e SMTP_USERNAME=wichtel \
  -e SMTP_PASSWORD=geheim -e SMTP_FROM=wichtel@example.org \
  -e TRUST_PROXY=true \
  wichtelmat
```

## Konfiguration

| Variable | Standard | Bedeutung |
| --- | --- | --- |
| `BASE_URL` | `http://localhost:8080` | Öffentliche Adresse. Steht in allen E-Mail-Links. Bei `https://` werden Cookies als `Secure` gesetzt. |
| `LISTEN_ADDR` | `:8080` | Adresse, auf der der Server lauscht. |
| `DB_PATH` | `data/wichtelmat.db` | Pfad der SQLite-Datei. |
| `APP_NAME` | `Wichtelmat` | Anzeigename in Oberfläche und E-Mails. |
| `SMTP_HOST` | leer | Mailserver. Leer: E-Mails werden nur protokolliert (Entwicklung). |
| `SMTP_PORT` | je nach `SMTP_TLS` | 587, 465 oder 25. |
| `SMTP_TLS` | `starttls` | `starttls`, `tls` (implizit) oder `none`. |
| `SMTP_USERNAME`, `SMTP_PASSWORD` | leer | Zugangsdaten für den Mailserver. |
| `SMTP_FROM` | leer | Absender, z. B. `Wichtelmat <wichtel@example.org>`. Pflicht, wenn `SMTP_HOST` gesetzt ist. |
| `TRUST_PROXY` | leer | `true`, wenn ein eigener Reverse-Proxy davor steht. Die Client-Adresse für die Anfragebegrenzung stammt dann aus `X-Forwarded-For`. |
| `IMPRINT_FILE` | leer | Textdatei mit dem Impressum. |
| `ADMIN_EMAILS` | leer | Kommagetrennte Adressen der Betreiber. Ein Konto mit einer dieser Adressen erhält Zugriff auf `/admin`, sobald die Adresse bestätigt ist. An diese Adressen gehen Warnungen und der tägliche Kurzbericht. Leer: keine Betreiberoberfläche, keine Warnmails. |
| `MAIL_QUOTA_USER_DAY` | `150` | E-Mails an Dritte je Konto und Kalendertag. Weitere werden angehalten. `0` schaltet die Grenze ab. |
| `MAIL_QUOTA_TOTAL_DAY` | `500` | E-Mails an Dritte insgesamt je Kalendertag. `0` schaltet die Grenze ab. |
| `ALERT_SIGNUPS_PER_HOUR` | `20` | Ab so vielen neuen Konten pro Stunde wird der Betreiber gewarnt. `0` schaltet die Warnung ab. |
| `TZ` | UTC | Zeitzone für Datums- und Zeitangaben, z. B. `Europe/Zurich`. |

## Betreiberoberfläche und Schutz vor Missbrauch

Betreiber wird, wer ein gewöhnliches Konto mit einer Adresse aus
`ADMIN_EMAILS` anlegt und die Adresse über den zugesandten Link bestätigt.
Ohne Bestätigung gibt die Adresse keine Rechte; sonst könnte jede Person das
Konto vor dem Betreiber anlegen. Für alle anderen antwortet `/admin` mit
«nicht gefunden». Zusätzlich empfiehlt sich eine zweite Schranke im
Reverse-Proxy, etwa HTTP-Basic-Auth für den Pfad `/admin`.

Die Oberfläche zeigt:

- **Übersicht**: offene Warnungen, Kennzahlen zu Konten, Aktionen und
  Versand, die letzten 14 Tage, die neuesten Konten und zwei Notschalter
  (Registrierung schliessen, Versand an Dritte stoppen).
- **Konten**: Suche, Zustand und Versandmengen je Konto. Je Konto die
  Aktionen mit Titel, Einladungstext, Mengen und Mail-Domains der
  Eingeladenen. Eingriffe: sperren, entsperren, löschen, angehaltene
  Nachrichten freigeben oder verwerfen, einzelne Aktionen löschen.
- **Versand und Missbrauch**: angehaltene und nicht zustellbare Nachrichten,
  Missbrauchsmeldungen, Sperrliste.
- **Protokoll**: Eingriffe der Betreiber und alle Warnungen.

Namen und Adressen der Wichtel, Wunschzettel, Postanschriften und die
Zuordnung zeigt die Oberfläche nicht.

Die Schutzmechanismen im Einzelnen:

- **Adressbestätigung**: Ein Konto versendet erst nach Bestätigung der
  eigenen Adresse E-Mails an Dritte. Bis dahin warten die Nachrichten im
  Postausgang. Unbestätigte Konten werden nach 7 Tagen gelöscht. Konten, die
  vor Einführung der Bestätigung bestanden, haben keine solche Frist.
- **Kontingente**: Erreicht ein Konto oder die Installation das
  Tageskontingent, werden weitere Nachrichten angehalten, bis der Betreiber
  sie freigibt oder verwirft. Adressbestätigungen, Kennwort-Mails und Mails
  an den Betreiber sind ausgenommen.
- **Sperr- und Meldelink**: Jede Einladung enthält einen Link, über den die
  eingeladene Person weitere Einladungen sperrt oder die Einladung meldet.
  Die Sperrliste enthält nur Hashwerte der Adressen.
- **Warnungen**: erreichtes Kontingent, Missbrauchsmeldung, viele
  Registrierungen, endgültig nicht zustellbare Nachricht, fünf gescheiterte
  Zustellversuche in Folge. Jede Warnung erscheint in der Übersicht und geht
  per E-Mail an `ADMIN_EMAILS`. Dieselbe Warnung wird nicht wiederholt,
  solange sie offen ist oder jünger als 24 Stunden.
- **Kurzbericht**: einmal täglich nach 07:00 Uhr, sofern es am Vortag neue
  Konten oder Aktionen gab oder Warnungen, angehaltene oder nicht zustellbare
  Nachrichten offen sind.

Grenzen: Warnmails laufen über denselben Mailserver wie alle anderen
Nachrichten. Fällt er aus, erreicht die Warnung den Betreiber erst nach der
Störung; ebenso erfährt der Betreiber nichts, wenn der Dienst selbst
stillsteht. Dafür braucht es eine Überwachung von aussen, zum Beispiel einen
regelmässigen Abruf von `/healthz`. Rückläufer (Bounces) und
Spam-Beschwerden, die erst nach der Annahme durch den empfangenden Server
entstehen, sieht die Anwendung nicht; sie gehen an das Postfach des
Absenders.

## Betrieb

- **TLS**: Die Anwendung spricht HTTP. Für den öffentlichen Betrieb gehört ein
  Reverse-Proxy mit TLS davor, und `BASE_URL` muss mit `https://` beginnen.
- **E-Mail-Zustellung**: Die Anwendung hängt vollständig von der Zustellung ab.
  Die Absenderdomain braucht SPF, DKIM und DMARC, sonst landen Einladungen im
  Spam-Ordner.
- **Eine Instanz**: Anfragebegrenzung und Mail-Worker liegen im Prozess. Die
  Anwendung ist für genau eine laufende Instanz ausgelegt.
- **Sicherung**: Gesichert wird die SQLite-Datei samt `-wal`-Datei, am
  einfachsten mit `sqlite3 wichtelmat.db ".backup sicherung.db"`.
- **Vertraulichkeit**: Die Zuordnung liegt unverschlüsselt in der Datenbank.
  Wer Zugriff auf die Datei hat, kann sie lesen.
- **Rechtliches**: Impressum und die Angaben zur verantwortlichen Stelle in der
  Datenschutzerklärung muss der Betreiber ergänzen.

## Aufbau

| Pfad | Inhalt |
| --- | --- |
| `cmd/wichtelmat` | Hauptprogramm, Konfiguration, Löschlauf, Kurzbericht |
| `internal/draw` | Auslosung |
| `internal/store` | Schema und Datenbankzugriffe, Auswertungen für den Betrieb |
| `internal/mailer` | Mail-Aufbau, SMTP-Versand, Postausgang, Versandregeln |
| `internal/ops` | Warnungen und Kurzbericht an den Betreiber |
| `internal/web` | HTTP-Handler, Vorlagen, Stylesheet |

### Auslosung

Gesucht ist eine Zuordnung, in der niemand sich selbst zieht und keine
Ausnahme verletzt wird. Zuerst wird eine Zufallspermutation gezogen und
verworfen, bis sie gültig ist; jede gültige Zuordnung ist dabei gleich
wahrscheinlich. Gelingt das wegen sehr enger Ausnahmen nicht, liefert ein
randomisiertes Matching eine gültige, aber nicht mehr exakt gleichverteilte
Zuordnung. Zufallsquelle ist der Generator des Betriebssystems.

Zuordnung, Statuswechsel und Ergebnis-Mails werden in einer Transaktion
gespeichert. Der Versand erfolgt danach aus dem Postausgang mit
Wiederholungen über rund einen Tag.

## Tests

```bash
go test ./...
```
