# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.7.0] - 2027-01-01

### Added

- `integrations/sql`: logs the slow queries of a `database/sql` pool, without the values of their arguments.
- `schemas`: the current payload contract and the shared retry policy, checked by a test.

### Fixed

- `Retry-After` is respected up to 5 seconds. A longer value stops the retries at once.
- User names and passwords are removed from captured URLs.
- Batches are also split before they exceed the 16 MiB request limit.

## [0.6.0] - 2027-01-01

### Added

- `integrations/nethttp`: added `WithPathTemplate(func(*http.Request) string)` and `WithPathRedactor(func(string) string)` options so handled 5xx error messages, `details["path"]`, transaction names and context, and captured request URLs use the resolved route template or redacted path instead of raw `r.URL.Path` values (preventing secrets such as ingest keys from leaking into events and fingerprints).
- `core`: added `Transaction.SetName(string)` to allow updating a transaction name after route matching completes.

### Fixed

- Secrets in breadcrumbs, captured transport payloads and URL query parameters are masked.
- Events with an empty message are kept, batches are split at 1000 events, and `Flush` waits for a background send that is already running.

### Changed

- Updated `google.golang.org/grpc` and `golang.org/x/net`.
