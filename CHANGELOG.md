# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- `integrations/nethttp`: added `WithPathTemplate(func(*http.Request) string)` and `WithPathRedactor(func(string) string)` options so handled 5xx error messages, `details["path"]`, transaction names and context, and captured request URLs use the resolved route template or redacted path instead of raw `r.URL.Path` values (preventing secrets such as ingest keys from leaking into events and fingerprints).
- `core`: added `Transaction.SetName(string)` to allow updating a transaction name after route matching completes.
