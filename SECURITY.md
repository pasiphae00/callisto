# Security

Callisto holds keys and signs transactions, so a flaw in it can cost money. Reports are
welcome.

## Reporting a problem

Please report it privately, not in a public issue: use **Report a vulnerability** under the
Security tab of this repository. Say what you did, what happened, and what you expected.
A way to reproduce it on a test network, with a throwaway key, is the most useful thing you
can send. Never send a real seed phrase or private key.

Please give us a reasonable time to fix it before you publish.

## What counts

Anything that breaks a promise in the README's security model, in particular:

- key material reaching disk unencrypted, a log, the config, or the network, or staying in
  memory after lock;
- a signature produced without the review, or over something other than what the review
  showed (including a decoded call that misstates its calldata);
- a keystore opened without its passphrase, or Touch ID unlock without the biometric check;
- an update installed without a valid maintainer signature;
- untrusted text (token names, ENS, dApp or imported-proposal content) spoofing the UI;
- an imported Safe proposal or signature accepted without verification.

## What is known

Callisto has had an internal review ([docs/security-review-2026-07.md](docs/security-review-2026-07.md))
but no independent audit. File wiping is best-effort on SSDs. The default RPC token is a
shared access key, not a secret. A malicious RPC endpoint can lie about chain state; the
simulation and balances are only as honest as the endpoint. Ways to make any of these
better are welcome as ordinary issues.
