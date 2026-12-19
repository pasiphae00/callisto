# Disclaimer

Callisto is provided "as is", without warranty of any kind. The terms that govern this are
sections 15 and 16 of the [license](LICENSE). This page says in plain words what they mean
for software of this kind. If the two ever differ, the license is what counts.

## What you are running

Callisto is a self-custody wallet. It holds keys on your machine, or asks your hardware
wallet to sign, and sends what you sign to a blockchain. There is no account, no server
that holds your funds, and nobody who can reverse a transaction or recover a key.

Callisto is built to make mistakes harder: keys are encrypted at rest, every signature is
preceded by a decoded review, transactions can be simulated first, and updates are
signature-checked. These measures reduce risk. They do not remove it, and none of them is
guaranteed to work.

## What that means

- **Transactions are final.** A signed and broadcast transaction cannot be undone. Read
  the review before you sign, and check the address and amount on your hardware wallet's
  own screen.
- **You are responsible for your keys.** Your recovery phrase is your only backup. Lose it
  and the passphrase, and the funds are gone; let someone else see it, and they are theirs.
- **The review and the simulation are aids, not guarantees.** A decoded call can be
  incomplete, a simulation runs against a state that may change before inclusion, and an
  RPC endpoint can return wrong data. A clean simulation does not mean a transaction is
  safe.
- **Other people's contracts are other people's code.** Curated actions (Lido, Aave, WETH,
  Safe) and anything reached over WalletConnect call contracts Callisto does not control.
  They can have bugs, be paused, or change. Borrowing can be liquidated.
- **Your RPC endpoint sees what you do.** Addresses you look up and transactions you send
  go to the endpoint you are connected to, under its operator's terms. The default
  endpoints are a convenience and come with no availability promise.
- **You are responsible for the law where you are**, including tax and sanctions rules.
  Nothing in Callisto is financial, legal or tax advice.
- **It is early, unaudited software.** Callisto is pre-1.0 and has had no independent
  security audit. It can have bugs that lose funds. Hardware-wallet flows are tested by
  hand, not automatically. Prefer small amounts.

The authors and contributors are not liable for any loss or damage that comes from using
it, to the extent the law allows.
