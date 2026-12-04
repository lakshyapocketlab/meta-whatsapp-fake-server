# Security Policy

## Supported versions

Only the latest release receives security fixes.

## Reporting a vulnerability

Please do not open a public issue. Report it privately through
[GitHub security advisories](https://github.com/lakshyapocketlab/meta-whatsapp-fake-server/security/advisories/new),
or email support@lakshyapocketlab.com with the subject "Security".

Include the affected version, steps to reproduce and the impact you see. We will acknowledge
the report, keep you updated and credit you when the fix ships, if you wish.

## Scope

This is a test tool. Its control API is unauthenticated by design, so exposing it to an
untrusted network is a deployment choice, not a vulnerability (see the README). Reports about
ways to crash the server, exhaust its memory despite the built-in limits, or reach hosts other
than the configured webhook URL are in scope.
