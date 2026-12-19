# Contributing to ShelfBox

Thank you for contributing to ShelfBox!

## Local Development & Verification

```bash
# Run Go static analysis and offline unit/race tests
go vet ./...
go test -count=1 -race -v ./...

# Validate zero-build vanilla ES module syntax in web/
for f in web/*.js web/views/*.js; do node --check "$f"; done

# Run locally with SQLite (single-user AUTH_MODE=none)
cp .env.example .env
go run ./cmd/shelfbox
```

## Contribution Guidelines

- **Zero-Build Frontend:** Keep [`web/`](web/) as clean vanilla HTML/CSS/ES modules without introducing bundlers or transpilation steps.
- **Offline-Safe Tests:** Keep Go unit tests deterministic and offline-safe using HTTP/WebSocket test servers and mocks.
- **No Secrets or Internal Infrastructure:** Never commit `.env`, API keys (`AIza…`), service account JSONs, internal cluster hostnames, or personal data.
- **Security & Tenant Isolation:** Any new endpoint or storage helper must preserve `db.UserIDFromContext`, CSRF/Origin validation, and `SECURITY.md` invariants.
- **Licensing:** By submitting a contribution, you agree that your work is licensed under the project's [CC BY-NC-SA 4.0](LICENSE.md) license.
