# Security

## How to run Segno safely

Segno is made for a home network. It speaks plain HTTP, so on its own it does not protect passwords or music on the way.

- **Away from home, use a VPN** (WireGuard, Tailscale and the like). This is the recommended way: nobody else can reach
  Segno at all.
- **Or put a reverse proxy with HTTPS in front of it.** Then anyone can reach the sign-in page. Set `trusted_proxies`, so
  that Segno sees who is signing in, and use long passwords. The
  [install guide](docs/install.md#behind-a-reverse-proxy) shows how.
- **Never forward Segno's own port to the internet.**
- **Make the first start on a network you trust**, and create your account right away: the first person to open the page
  becomes the admin.
- Give an account only to people you trust. Every user can play the whole library. Admins can also delete albums.
- The data folder and its backups hold the database with the password hashes. Keep them private.

## What Segno does

- Passwords are stored as bcrypt hashes and device tokens as SHA-256 hashes. A device's token can be revoked on the Devices
  page, and a password change signs out all of the user's devices.
- After ten failed sign-ins from one address within 15 minutes, that address has to wait.
- Segno never changes the contents of your music files.
- It sends no usage data. It contacts only the artwork sources in its config file, and the image addresses they return,
  but never a private one.

## Supported versions

Only the newest version gets fixes.

## Reporting a problem

Please do not open a public issue for a security problem. Use **Report a vulnerability** on the repository's Security tab,
which only the maintainer can read. Say which version you run, what happens and how to repeat it.

Segno is a hobby project with a single maintainer. Reports are read and fixed on a best-effort basis: there is no promised
response time and no bug bounty.
