# Cheese Night

Four couples each bring two cheeses and one meat, and everyone scores everyone else's out of five on appearance, aroma, taste and mouthfeel. The host announces the winners from their phone, then shares the full scores.

Yes, you're welcome to read the code. No, you still can't score your own cheese.

## Run it

```sh
DEV_MAIL=1 HOST_EMAIL=you@example.com go run .
```

Open http://localhost:8080 and sign in with that email. `DEV_MAIL=1` prints sign-in links in the terminal instead of emailing them, so never set it on the real site.

| Setting | What it is |
| --- | --- |
| `HOST_EMAIL` | The host's email. Required. Everyone else is added on the Host tab. |
| `HOST_NAME` | The host's name. Defaults to `Host`. |
| `BASE_URL` | The address guests use, with the port. Defaults to `http://localhost:8080`. |
| `RESEND_API_KEY`, `MAIL_FROM` | For sending email with [Resend](https://resend.com). Required unless `DEV_MAIL=1`. |
| `DATA_DIR` | Where the SQLite database lives. Defaults to `data`. |
| `BACKUP_DIR` | Where backups go, every ten minutes if anything changed. Defaults to `DATA_DIR/backups`. |
| `ADDR` | What to listen on. Defaults to `:8080`. |

Run one copy at a time: it keeps everything in a single SQLite file.

## Test it

```sh
go test -race ./...                              # rules, results, sign-in and break-in attempts
go build -o cheese-night . && node e2e/night.mjs # a whole night on eight phones, needs Playwright
docker build -t cheese-night:test . && e2e/image.sh cheese-night:test
```
