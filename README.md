# BSB EdgeOne Mirror (`bsb.nkbe.top`)

Lightweight Tencent EdgeOne Makers edge mirror & caching proxy for [BilibiliSponsorBlock](https://github.com/BilibiliSponsorBlock/server).

## Features
- Edge caching (`s-maxage=60` for `200`, `s-maxage=30` for `404`) on read-only segment/label/lock queries (`/api/skipSegments*`, `/api/lockCategories*`, `/api/videoLabels*`, etc.)
- Direct pass-through (`Cache-Control: no-store`) for writes (`POST` submissions, voting) and dynamic status/user endpoints
- Automatic failover from primary (`https://bsb.prts.cc`) to fallback (`https://bsb.mugendaimewtype.com`) on `5xx` or timeout
- Full CORS & `OPTIONS` preflight support

## Deployment (Tencent EdgeOne Makers)
1. Push this repository to GitHub.
2. Create a new project in EdgeOne Makers:
   - Framework Preset: `Other` / `None`
   - Output Directory: `public`
   - Build / Install Command: leave empty
3. Bind custom domain `bsb.nkbe.top` in EdgeOne **Domain Management** and add the CNAME record (`DNS only` / gray cloud) in Cloudflare DNS.
4. Optional environment variables:
   - `BSB_PRIMARY_ORIGIN` (default: `https://bsb.prts.cc`)
   - `BSB_FALLBACK_ORIGIN` (default: `https://bsb.mugendaimewtype.com`)
