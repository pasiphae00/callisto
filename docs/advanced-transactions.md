# Advanced transaction preparation — design & scope

Callisto's take on DESIGN.md's "Complex transaction preparation" phase: let a Safe reach
common ecosystem actions (wrap ETH, stake with Lido, wrap/unwrap wstETH, request/claim a
Lido withdrawal) as reviewed, signable **proposals**, built from a curated in-code
registry.

## Scope decision (2026-07)

**This is a Safe-only feature.** EOAs interact with the ecosystem by linking the active
account to a dApp over **WalletConnect** and using the dApp's native flows — that's
strictly better than re-implementing each protocol's UX in Callisto. A Safe *can't* drive
a synchronous dApp handshake (see `docs/safe-walletconnect-research.md`: a dApp expects a
tx hash back from `eth_sendTransaction`, but a Safe tx is propose → collect M signatures →
execute, which doesn't exist yet at request time — n-of-M is impossible synchronously).
So curated on-Safe preparation is how a Safe reaches the same actions.

Consequences:
- The standalone "Prepare" pane and the **optional Claude/AI resolver were removed.** With
  the feature scoped to a small, discoverable curated set on a Safe, a natural-language
  front end wasn't earning its complexity. The registry (`internal/actions`) stays; it's
  reachable from the Safe pane's **Build** sub-tab. If NL intent ever returns, it plugs in
  above the registry without changing the trust model.

## Safety principle (unchanged)

Only pre-vetted contracts/functions are ever executable. Each action is a **curated Go
builder** — per-chain address, ABI, deterministic `encode()`, and a human-readable
`describe()` — so the review shows the decoded contract/function/params, never raw
calldata, and the user gives final confirmation. Adding a protocol = adding a
code-reviewed registry entry.

## Architecture (shipped)

```
Safe pane → Build tab
   │  pick a curated action + fill params
   ▼
[action registry]  internal/actions — per-chain address, ABI, encode(), describe(),
   │                and a declared approval requirement (token, spender, amount)
   ▼
[approval check]  read live allowance from the Safe; batch any needed approve()s
   │               atomically with the action via MultiSendCallOnly (one proposal)
   ▼
[review]  decoded action (+ batched approvals) + Safe nonce + safeTxHash
   ▼
[Safe proposal]  collect owner signatures, execute — existing Safe pipeline
```

Actions today (mainnet): `weth.wrap`/`unwrap`, `lido.deposit`, `wsteth.wrap`/`unwrap`,
`lido.withdraw` (request), `lido.claim`, `aave3.borrow`, `aave3.borrow_send`. Each
declaring its approval need lets the pipeline batch `approve` + action into one atomic
MultiSend, so owners never approve separately.

## Multi-step actions (shipped: fixed sequences)

An action may return follow-up calls (`Prepared.Then`). The pipeline packs
`approvals + Call + Then` — whenever that is more than one call — into a single
`MultiSendCallOnly` SafeTx: one proposal, one execution, all-or-nothing.

- **`aave3.borrow_send`** — `Pool.borrow(asset, amount, 2 /*variable*/, 0, safe)` then
  `asset.transfer(recipient, amount)`. The Safe needs existing Aave collateral.
- **Fixed amounts only.** A later step uses a quantity known at preparation, never an
  earlier step's *output*. Borrow-then-send fits (borrow X, send X); "swap, then deposit
  whatever came out" does not — that is the piping problem below.
- **Pre-flight** (`Action.precheck`): live reads that reject a request that can't succeed
  and add context rows to the review. Advisory; the simulation is the real check.
- **Decode on the way back in** — `safe.DecodeMultiSend` + `actions.Describe` +
  `safe.DescribeSelfCall` render any stored/imported proposal from its calldata
  (`internal/ui/safe_decode.go`). Strict: exact selector, arguments consume all bytes,
  Aave `borrow` only on the vetted Pool; otherwise "unrecognized call".

Adding a sequence = a registry entry whose `build` returns `Then` steps, plus `Describe`
cases for any new function so co-owners see it decoded. Adding a chain to Aave = adding
its Pool to `aaveV3Pool` after the two-way provider check in the integration test.

## Next

- **More Aave v3** (supply, repay, withdraw; L2 Pools) and other venues (Uniswap V3
  trade) as registry entries — same Build→proposal path.
- **More fixed sequences** (e.g. supply + borrow, repay + withdraw).
- **Asset diffs for MultiSend** in the simulation (P3b, `docs/transaction-simulation.md`)
  — today a batch gets the revert check, not the per-asset preview.
- **Output piping** — see the DeFiSaver note below; a later, separate effort.

## The DeFiSaver / multi-step problem

DESIGN.md mandates the DeFiSaver SDK + RecipeExecutor for multi-step transactions. Two
hard facts:

1. **The SDK is JavaScript/TypeScript** (~77% TS). Callisto is Go with a minimal
   dependency set and no JS runtime — using the SDK directly is out; we'd re-implement the
   recipe ABI-encoding in Go (action structs + `executeRecipe`), which is real,
   security-sensitive work. Sources to mine for P-multi:
   - Contracts: <https://github.com/defisaver/defisaver-v3-contracts>
   - SDK encoding (`DEV.md` / `ACTIONS.md`): <https://github.com/defisaver/defisaver-sdk>
2. **Recipes need parameter piping** — feeding one action's *output* into the next ("deposit
   the **full amount** received") via subData placeholders. Plain batching can't express it.

Options, increasing effort: **A. Safe MultiSend** (atomic, fixed amounts, no piping — what
we already use for approve+action); **B. hand-encode DeFiSaver recipes in Go** (full
piping, honors the mandate, intricate + must be verified against the JS SDK's output);
**C. alternatives** (Enso, Furucombo — similarly JS-first, no clear Go win).

**Status:** MultiSend (A) is what shipped for fixed sequences (recorded in DESIGN.md).
Evaluate B for true piping later, and record a further DESIGN.md deviation if
hand-encoding proves the better fit than the mandated SDK (a MUST worth re-examining
given the Go/JS mismatch).

## Approvals (done)

An action *declares* its approval requirement (token, spender, amount). The pipeline reads
the Safe's live allowance and, if short, bundles the `approve` with the action atomically
in one MultiSend proposal — so nothing is approved as a separate step. (The EOA path —
EIP-7702 atomic batching from a plain EOA, live since Pectra — is moot now that EOAs use
WalletConnect; see `docs/account-abstraction-research.md`.)
