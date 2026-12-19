<p align="left">
  <img src="images/CALLISTO-NASA-GALILEO-transparent-small.PNG" alt="Callisto" width="160">
</p>

<h1 align="left">Callisto</h1>

<p align="left">
  <em>A lightweight, powerful, desktop Ethereum wallet management system.</em>
</p>

<p align="left">
  <a href="https://github.com/pasiphae00/callisto/blob/main/FEATURES.md">Features</a> ·
  <a href="https://github.com/pasiphae00/callisto/blob/main/CHANGELOG.md">Changelog</a> ·
  <a href="https://github.com/pasiphae00/callisto/blob/main/DESIGN.md">Design</a> ·
  <a href="https://github.com/pasiphae00/callisto/blob/main/PRINCIPLES.md">Principles</a> ·
  <a href="https://github.com/pasiphae00/callisto/blob/main/RELEASING.md">Releasing</a> ·
  <a href="https://github.com/pasiphae00/callisto/blob/main/docs/security-review-2026-07.md">Security Review</a>
</p>

· · ·

<p align="left">
  <a href="https://github.com/pasiphae00/callisto/releases"><strong>Download here</strong></a>
</p>

---

Callisto is a multi-wallet manager for the Ethereum ecosystem, written in Go. It runs entirely on your machine, talks to a node you choose, and keeps signing keys under your control — no telemetry, no accounts.

It manages hot wallets, Trezor and Ledger hardware wallets, and Safe multisigs from one interface, and acts as a [WalletConnect](https://walletconnect.network/) wallet for any web3 app.

_Screenshots [here](./FEATURES.md)._

> **Status: pre-1.0 (`v0.17.0`).** A native, self-updating desktop app. Unaudited, no warranty — read the [disclaimer](DISCLAIMER.md). What's still planned is under [Roadmap](#roadmap).

## Features

- **Networks.** One-click **Switch chain** across Ethereum, Base, Arbitrum One, Optimism, Polygon, zkSync Era, BNB Smart Chain and Robinhood Chain, each with a default public RPC. Ethereum defaults to a maintainer-run **archive** node and fails over to [Flashbots Protect](https://protectrpc.flashbots.net/about). Add your own `https://` or `wss://` endpoints (optional bearer auth). Callisto never switches chain on its own: an endpoint that stops answering is flagged and retried.
- **Hot wallets.** Import a BIP-39 seed once and set a passphrase; it is stored only as a scrypt + AES-GCM keystore. Change passphrase, reveal a key, export an encrypted backup, derive more accounts, import a raw key / MetaMask JSON / watch-only address, idle auto-lock, Touch ID unlock on macOS.
- **Hardware wallets.** Ledger and Trezor over direct USB — **no Trezor Suite or Bridge needed**. Trezor hidden (passphrase) wallets are supported.
- **Balances.** ETH and ERC-20 holdings are discovered from on-chain transfer history and refresh on their own. Hide spam tokens, or add a token by address. The native asset and explorer follow the connected chain.
- **ENS everywhere.** Addresses show their primary ENS name (forward-verified); recipient fields accept names or EIP-55-checked addresses.
- **Send.** ETH or ERC-20 with a decoded pre-signature review (calldata, nonce, EIP-1559 fees, max fee) and a **Standard / Fast / Rapid** fee priority. Inclusion and execution status are tracked live.
- **Simulation before signing.** Every review simulates the transaction through your own RPC — no third-party service. A transaction that would **revert** is flagged with its decoded reason; **Simulate…** previews the asset changes. Covers Send, WalletConnect requests and Safe proposals, including Safes below their threshold.
- **Approvals.** Every outstanding ERC-20 and Permit2 allowance for the active wallet, unlimited ones flagged, each revocable with a reviewed transaction. Full history needs an archive RPC.
- **Safe multisig.** Import a [Safe](https://safe.global) by address — no Safe transaction service involved.
  - **Propose** transfers or owner/threshold changes, collect signatures by switching unlocked owners (hot, Ledger, Trezor), then execute — or reject with a same-nonce cancellation.
  - **Build** curated actions as proposals: wrap/unwrap WETH, Lido stake / wrap / withdraw / claim, Aave v3 borrow. Required approvals are batched in, and **multi-step actions** run as one atomic transaction (MultiSend) — Aave v3 **borrow and send** borrows a token and transfers it on, both or neither.
  - **Review** lists what a proposal's calldata does, call by call, decoded from the bytes rather than its label.
  - **Distributed signing**: export a proposal as text or a file, a co-owner imports, signs and sends a signature back. On import the `safeTxHash` is recomputed and every signature checked against the current owners.
- **WalletConnect.** Paste a dApp's WC link, approve a session, then review and sign its transaction, `personal_sign` and typed-data requests. WC v2 is implemented from scratch; hot, Ledger and Trezor all work.
- **History.** A local record of every transaction Callisto prepared, with status, gas and explorer links.

## Install & run

### Download a release (recommended)

From the **[releases page](https://github.com/pasiphae00/callisto/releases)**:

1. Download the archive for your platform — `Callisto-v<version>-darwin-arm64.zip` / `-darwin-amd64.zip` (macOS) or `-linux-amd64.tar.gz` (Linux).
2. **(Recommended) verify it:** `shasum -a 256 -c SHA256SUMS`. `SHA256SUMS` is ed25519-signed (`SHA256SUMS.sig`) with the maintainer key the in-app updater also checks.
3. Unzip and, on macOS, move **`Callisto.app`** to **/Applications**.

macOS builds are Developer ID signed and notarized, so they open with no Gatekeeper prompt. On **Linux**, hardware wallets need the usual `udev` rules, and Touch ID unlock is macOS-only.

**Updating:** Settings → **Check for updates** verifies the newest release against the maintainer key, installs it and restarts. Wallets, RPC config and history are kept.

### Build from source

Needs **Go 1.26+** and a C toolchain (Fyne uses CGo — see its [prerequisites](https://docs.fyne.io/started/)).

```sh
git clone https://github.com/pasiphae00/callisto.git
cd callisto
go run ./cmd/callisto
```

For a native app bundle, `make package-mac` / `make package-linux` — see [RELEASING.md](RELEASING.md).

## Quick start

1. **Connect.** Callisto auto-connects to its default mainnet endpoint (status dot turns green). Change endpoints or chain in **Settings**.
2. **Add a wallet.** **Wallets → Add hot wallet…** (use a throwaway seed to experiment), or **Add hardware…** for a Ledger/Trezor.
3. **Assets** → balances. **Approvals** → review and revoke allowances.
4. **Send** → asset, recipient (address or ENS), amount, **Prepare transfer**, review, **Sign & send**.
5. **Safe** → **Import Safe…**, propose a transfer or a **Build** action, sign with each owner, **Execute** at threshold.
6. **WalletConnect** → connect to dApps. **History** → what you've sent.

## Security model

- **Seeds are stored only encrypted.** scrypt + AES-256-GCM under your passphrase, in a `0600` file. The config holds descriptors only, never key material.
- **Keys are in memory only while unlocked**, and zeroed on lock, auto-lock, disconnect or exit. HD derivation is implemented in-house on go-ethereum's secp256k1 — no extra dependency in the signing path.
- **Your recovery phrase is your backup.** The passphrase is never stored and does not replace it. File wiping is best-effort on SSDs.
- **Hardware wallets** keep keys on the device; Callisto only requests signatures you confirm there.
- **Every signature follows a decoded review**, and a transaction is signed only on the chain it was reviewed on.
- **No telemetry.** The only outbound connections are your RPC endpoint and services you use (WalletConnect relay, update check). The default endpoint's bearer token is a shared, rate-limited access key, not a secret. For maximum privacy, use your own node.
- **Updates are signature-verified** against an embedded ed25519 maintainer key before anything is written.
- **Untrusted text is sanitized.** Token names, ENS names and dApp-supplied text are stripped of bidi/zero-width/control characters, and approvals are decoded so an "approve unlimited" can't hide in calldata or behind a label.

> ### ⚠ Not yet formally audited
>
> Callisto has had an internal source-level review
> ([docs/security-review-2026-07.md](docs/security-review-2026-07.md)) but **no independent
> security audit**. Treat it as pre-1.0 software: **prefer small amounts and review every
> transaction on-screen.** To report a problem, see [SECURITY.md](SECURITY.md).

## Configuration & data

Under your OS config directory (`~/Library/Application Support/callisto/` on macOS):

- `config.json` — RPC endpoints, wallet descriptors, imported Safes, added tokens. No secrets.
- `keystores/<id>.json` — encrypted hot-wallet seeds; the only place seed material is stored.
- `callisto.db` — SQLite: history, Safe proposals and signatures, discovered/hidden tokens, address book.

## Development

```sh
go build ./...                                   # build everything
go test ./...                                    # unit tests
go test ./internal/tx                            # a single package
go test -run TestEstimateFees ./internal/tx      # a single test
go vet ./...                                      # static checks

# Integration tests hit live public nodes and are excluded by default:
go test -tags integration ./...                  # (override endpoints via CALLISTO_TEST_RPC / CALLISTO_TEST_MAINNET_RPC)
```

On macOS the linker prints a benign `ignoring duplicate libraries: '-lobjc'` warning from Fyne's CGo driver — not an error.

### Architecture

The GUI (`internal/ui`) is a thin layer over independent domain packages; the domain never depends on the UI, and all key material is isolated in the signer and keystore packages. New signer types, chains, and asset kinds slot in without touching transaction preparation, review, or broadcast.

| Package | Responsibility |
|---|---|
| `internal/chain` | Per-chain metadata (native asset, explorer) |
| `internal/rpc` | Endpoint config + connection manager (`Client` interface, head watcher) |
| `internal/address` | EIP-55 validation & display |
| `internal/ens` | ENS forward/reverse resolution (forward-verified) |
| `internal/signer`, `.../hot`, `.../hardware` | Signing interface; hot (seed) and Ledger/Trezor signers |
| `internal/keystore` | scrypt + AES-256-GCM encryption of hot-wallet seeds at rest |
| `internal/assets` | ETH + ERC-20 detection, discovery, metadata, unit conversion |
| `internal/tx` | Build, gas estimation, assembly, broadcast, inclusion |
| `internal/sim` | Pre-sign simulation: endpoint capability probe, revert check, asset diffs |
| `internal/safe` | Safe multisig: reads, safeTxHash, exec/admin encoding, MultiSend, proposals, envelopes |
| `internal/actions` | Curated ecosystem actions for the Safe Build tab (WETH, Lido, Aave v3) + calldata decoding |
| `internal/approvals` | ERC-20 + Permit2 allowance discovery and revocation |
| `internal/walletconnect` | WalletConnect v2 Sign (relay, envelope crypto, session engine) |
| `internal/history` | Transaction lifecycle records |
| `internal/config`, `internal/store` | JSON settings; SQLite store |
| `internal/updater` | Signature-verified in-app self-update |
| `internal/textsafe` | Sanitizes untrusted display strings |

See [`DESIGN.md`](DESIGN.md) for the specification, [`PRINCIPLES.md`](PRINCIPLES.md) for development principles, and [`RELEASING.md`](RELEASING.md) for the contribution workflow.

## Roadmap

- **Asset preview for Safe batches** (MultiSend proposals get the revert check today), and ERC-721/1155 deltas.
- **More Safe actions**: Aave v3 supply/repay/withdraw and L2 markets, Uniswap V3 trades, more fixed sequences, and output-piping recipes where a step uses an earlier step's result.
- **OS keychain on Linux and Windows.**
- **More signers**: GridPlus Lattice (pending a Go SDK) and additional account types.

## Credits

- Imagery: NASA/JPL's [Galileo](https://solarsystem.nasa.gov/) mosaic of Callisto (public domain).
- Type: [Berkeley Mono](https://usgraphics.com/products/berkeley-mono) by U.S. Graphics Company — proprietary, bundled under a separate font license, **not** covered by the GPL.
- `internal/signer/hardware/usbwallet` is a patched fork of go-ethereum's `accounts/usbwallet` (LGPL-3.0-or-later; notices kept in-file).

## License

GPL-3.0-or-later: see [LICENSE](LICENSE) and [NOTICE](NOTICE). Callisto comes with no
warranty; read the [disclaimer](DISCLAIMER.md) before you trust it with funds. Releases
bundle these files plus `THIRD-PARTY-LICENSES.txt` for the linked dependencies.

```
Callisto
Copyright (C) 2026 The Callisto Authors

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.
```
