# Pre-Deployment Verification Checklist (Auth & Edge)

These controls live outside the repository (Firebase Console and CDN/edge configuration) and **must be verified before staging or production deployment**.

## 1. Firebase Console Controls (Phone Auth & Abuse)

- [ ] **SMS Quotas & Billing Limits:** Confirm daily/hourly SMS quotas and billing alerts/caps are configured in Firebase Console / Google Cloud Billing.
- [ ] **Authorized Domains:** Confirm only intended staging and production hostnames are listed under *Authentication → Settings → Authorized domains* (remove unused preview/localhost domains in production).
- [ ] **reCAPTCHA Configuration:** Confirm invisible reCAPTCHA / Phone Auth abuse protection is active and bound to the authorized domains.
- [ ] **App Check Status:** Confirm App Check registration and enforcement status (code-level initialization in `src/lib/firebase.ts` remains optional until Console enforcement is confirmed live).
- [ ] **End-to-End Login & Abuse Tests:** Verify legitimate phone OTP login succeeds and rapid/automated abuse requests are throttled/rejected.

## 2. Staging & Production Edge Headers (C2-03)

- [ ] **Staging HSTS Verification:** Capture actual HTTPS response headers on the deployed staging hostname (`curl -sI https://<staging-host>/health`) and confirm `Strict-Transport-Security: max-age=31536000` is present without conflicting edge/Cloudflare `includeSubDomains` or `preload` directives until all subdomains are verified HTTPS.
