#!/usr/bin/env node
// Read-only probe of an Internxt account's tier-derived limits, using the session
// already stored by a logged-in @internxt/cli (v1.6.x). Prints NO secrets
// (no mnemonic, keys or tokens). Makes only GET requests.
//
// Usage:  node internxt-account-probe.js [path-to-@internxt/cli package dir]
//   default package dir: $(npm root -g)/@internxt/cli
//   in the internxt/webdav Docker image, run it with the container's node and pass
//   the CLI package path inside the container.
'use strict';
const path = require('node:path');
const { execSync } = require('node:child_process');

const pkgDir = process.argv[2] ||
  path.join(execSync('npm root -g').toString().trim(), '@internxt', 'cli');
require(path.join(pkgDir, 'node_modules', 'dotenv')).config({ path: path.join(pkgDir, '.env'), quiet: true });
const { ConfigService } = require(path.join(pkgDir, 'dist', 'services', 'config.service'));
const pkg = require(path.join(pkgDir, 'package.json'));

const GiB = 1024 ** 3, TiB = 1024 ** 4;
(async () => {
  const creds = await ConfigService.instance.readUser();
  if (!creds?.token) { console.error('Not logged in: run `internxt login-legacy` first.'); process.exit(2); }
  const drive = process.env.DRIVE_NEW_API_URL;            // https://gateway.internxt.com/drive
  const payments = drive.replace(/\/drive$/, '/payments'); // https://gateway.internxt.com/payments
  const headers = {
    Authorization: 'Bearer ' + creds.token,
    'internxt-client': pkg.clientName || 'internxt-cli',
    'internxt-version': pkg.version,
    'x-internxt-desktop-header': process.env.DESKTOP_HEADER,
  };
  const get = async (url) => {
    const r = await fetch(url, { headers });
    let body; try { body = await r.json(); } catch { body = null; }
    return { status: r.status, body };
  };

  const out = { probedAt: new Date().toISOString(), cliVersion: pkg.version, accountCreatedAt: creds.user?.createdAt };
  const limit = await get(`${drive}/users/limit`);
  const usage = await get(`${drive}/users/usage`);
  const fileLimits = await get(`${drive}/files/limits`);
  const tier = await get(`${payments}/products/tier`);
  const trash = await get(`${drive}/storage/trash/paginated?limit=5&offset=0&type=files&root=true`);

  out.quota = limit.status === 200
    ? { maxSpaceBytes: limit.body.maxSpaceBytes, TiB: +(limit.body.maxSpaceBytes / TiB).toFixed(3), TB: +(limit.body.maxSpaceBytes / 1e12).toFixed(3) }
    : limit;
  out.usage = usage.status === 200 ? { ...usage.body, totalTB: +(usage.body.total / 1e12).toFixed(3) } : usage;
  out.fileLimits = fileLimits.status === 200
    ? { ...fileLimits.body, maxUploadFileSizeGiB: fileLimits.body.maxUploadFileSize && fileLimits.body.maxUploadFileSize / GiB }
    : fileLimits;
  out.tier = tier.status === 200
    ? { label: tier.body.label, billingType: tier.body.billingType, productId: tier.body.productId,
        driveMaxSpaceBytes: tier.body.featuresPerService?.drive?.maxSpaceBytes }
    : tier;
  const items = trash.body?.result || trash.body?.items || trash.body || [];
  const withExpiry = Array.isArray(items) ? items.filter((i) => i.expiresAt && i.updatedAt) : [];
  out.trashRetentionDays = withExpiry.length
    ? Math.round((new Date(withExpiry[0].expiresAt) - new Date(withExpiry[0].updatedAt)) / 864e5)
    : 'unknown: trash a small test file, then re-run (expiresAt - updatedAt = retention)';

  // Tier family implied by the server's tier->limit table (drive-server-wip migrations, Oct 2026)
  const m = out.fileLimits.maxUploadFileSizeGiB, t = out.trashRetentionDays;
  out.inferredFamily =
    m === 100 ? 'Ultimate (lifetime or annual) or Pro business' :
    m === 50 ? 'Premium (lifetime or annual) or Standard business' :
    m === 10 && t === 7 ? 'Essential (lifetime or annual)' :
    m === 10 && t === 2 ? 'Legacy (pre-2025) or StackSocial: 200gb/2tb/5tb/10tb_individual' :
    m === 10 ? 'Essential, legacy or StackSocial (need trash retention to tell apart)' :
    'unknown / overridden';
  console.log(JSON.stringify(out, null, 2));
})().catch((e) => { console.error('probe failed:', e.message); process.exit(1); });
