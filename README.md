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
| `TZ` | UTC | Zeitzone für Datums- und Zeitangaben, z. B. `Europe/Zurich`. |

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
| `cmd/wichtelmat` | Hauptprogramm, Konfiguration, Löschlauf |
| `internal/draw` | Auslosung |
| `internal/store` | Schema und Datenbankzugriffe |
| `internal/mailer` | Mail-Aufbau, SMTP-Versand, Postausgang |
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
