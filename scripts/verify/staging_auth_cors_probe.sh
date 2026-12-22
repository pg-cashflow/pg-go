#!/usr/bin/env bash
set -euo pipefail

# Staging HTTP smoke checks for Chunk 2 (AUTH-03 CORS & trusted proxy) and
# read-only API health verification. Does NOT mutate data or send OTPs.
#
# Required env:
#   STAGING_BASE_URL   e.g. https://staging-api.example.com
#   ALLOWED_ORIGIN     e.g. https://staging.example.com
#
# Optional env:
#   EVIL_ORIGIN        defaults to https://evil.example.com

STAGING_BASE_URL="${STAGING_BASE_URL:?Set STAGING_BASE_URL (e.g. https://staging-api.example.com)}"
ALLOWED_ORIGIN="${ALLOWED_ORIGIN:?Set ALLOWED_ORIGIN (e.g. https://staging.example.com)}"
EVIL_ORIGIN="${EVIL_ORIGIN:-https://evil.example.com}"

echo "=== Staging CORS & Health Smoke Check ==="
echo "Target: ${STAGING_BASE_URL}"
echo "Allowed origin: ${ALLOWED_ORIGIN}"
echo "Hostile origin: ${EVIL_ORIGIN}"
echo

echo "--- 1. Health endpoint ---"
curl -sS -o /dev/null -w "GET /health -> HTTP %{http_code}\n" "${STAGING_BASE_URL%/}/health"

echo "--- 2. Hostile Origin preflight (must NOT echo evil origin in Access-Control-Allow-Origin) ---"
HOSTILE_ACAO="$(curl -sS -D - -o /dev/null -X OPTIONS \
  -H "Origin: ${EVIL_ORIGIN}" \
  -H "Access-Control-Request-Method: POST" \
  -H "Access-Control-Request-Headers: Content-Type, Authorization" \
  "${STAGING_BASE_URL%/}/api/auth/refresh" | grep -i '^access-control-allow-origin:' | tr -d '\r' || true)"
echo "Hostile ACAO header: ${HOSTILE_ACAO:-<absent>}"
if echo "$HOSTILE_ACAO" | grep -qiF "$EVIL_ORIGIN"; then
  echo "FAIL: Hostile origin was reflected in Access-Control-Allow-Origin!" >&2
  exit 1
fi
echo "PASS: Hostile origin not reflected."

echo "--- 3. Allowed Origin preflight (verify expected origin echoed) ---"
ALLOWED_ACAO="$(curl -sS -D - -o /dev/null -X OPTIONS \
  -H "Origin: ${ALLOWED_ORIGIN}" \
  -H "Access-Control-Request-Method: POST" \
  -H "Access-Control-Request-Headers: Content-Type, Authorization" \
  "${STAGING_BASE_URL%/}/api/auth/refresh" | grep -i '^access-control-allow-origin:' | tr -d '\r' || true)"
echo "Allowed ACAO header: ${ALLOWED_ACAO:-<absent>}"
if ! echo "$ALLOWED_ACAO" | grep -qiF "$ALLOWED_ORIGIN"; then
  echo "WARN: Allowed origin not echoed on /api/auth/refresh preflight; verify staging CORS_ALLOWED_ORIGINS."
fi

echo "--- 4. Spoofed X-Forwarded-For probe (manual log verification required) ---"
curl -sS -o /dev/null -w "GET /health with spoofed XFF -> HTTP %{http_code}\n" \
  -H "X-Forwarded-For: 203.0.113.99" \
  "${STAGING_BASE_URL%/}/health"
echo "ACTION REQUIRED: Confirm in staging request logs that client_ip is NOT 203.0.113.99."
echo "PASS: Staging CORS/health smoke script completed."
