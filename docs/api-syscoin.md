# Syscoin API Notes

Syscoin uses the standard Blockbook API V2 shape for base coin transactions and
extends it only where Syscoin Platform Token (SPT), NEVM bridge, or Syscoin Core
RPC behavior differs from ordinary Bitcoin-like chains.

## P2MR watch pages

A payment watch page can include up to 20 receive and 20 change roots. Account
and UTXO queries that include pending transactions scan up to 4,096 mempool
outpoints across those roots. Repeated entries for a transaction count toward
the limit. If the page exceeds the limit, the entire request fails. Query fewer
roots, query the address directly, or request confirmed data only.

## Transactions and UTXOs

SPT-aware inputs, outputs, and UTXOs include `assetInfo` when the indexed value
belongs to an asset allocation:

```json
{
  "assetInfo": {
    "assetGuid": "123456",
    "value": "100000000",
    "valueStr": "1.00000000",
    "symbol": "SYSX"
  }
}
```

`assetGuid` is the decimal Syscoin asset GUID. `value` is the raw integer asset
amount in the asset base unit. `valueStr` is formatted using the chain parser
decimal rules. `symbol` is included when asset metadata is available.

Transaction responses may also include:

- `tokenType`: the Syscoin SPT transaction class derived from the transaction
  version, such as `SPT`, `SPTAssetAllocationSend`,
  `SPTAssetAllocationMint`, `SPTSyscoinBurnToAllocation`,
  `SPTAssetAllocationBurnToSyscoin`, or `SPTAssetAllocationBurnToNEVM`.
- `memo`: the raw Syscoin memo bytes when present.

These fields appear on existing transaction endpoints, including
`/api/v2/tx/{txid}` and address transaction lists. They are omitted for ordinary
base coin transactions.

### Spending transaction lookups

The `syscoin` and `syscoin_testnet` package configurations enable
`-extendedindex`. This stores the spending transaction ID, input index, and
block height with each spent output during indexing. `/spending/{txid}/{vout}`
can then read the spender directly instead of scanning the output address's
transaction history. Transaction responses also include `spentTxId`,
`spentIndex`, and `spentHeight` where applicable, without requiring
`?spending=true`.

Existing Blockbook databases created without `-extendedindex` must be rebuilt
before using the updated service configuration. Changing the startup flag alone
does not backfill historical records and fails with `ExtendedIndex setting does
not match`. Build the new index in a separate database directory, retain the
original index for rollback, and verify synchronization and spending lookups
before switching public traffic. The Syscoin Core blockchain data does not need
to be rebuilt.

## Address Responses

Address responses retain the standard Blockbook `tokens` array for regular
token-like metadata and add Syscoin SPT fields where applicable:

- `usedAssetTokens`: number of SPT assets historically used by the address.
- `tokensAsset`: SPT asset balances and metadata associated with the address.
- `assetGuid`: the SPT asset GUID on token entries where the token represents a
  Syscoin asset.
- `unconfirmedBalanceSat`: unconfirmed SPT balance delta when mempool data is
  available.

The internal address filter supports a Syscoin asset transaction bitmask:

- `0`: all Syscoin/base coin transaction classes.
- `1`: base coin only.
- `2`: asset allocation send.
- `4`: SYS burn to asset allocation.
- `8`: asset allocation burn to SYS.
- `16`: asset allocation burn to NEVM.
- `32`: asset allocation mint.

## Sending Raw Transactions

Syscoin accepts the standard raw transaction body and also JSON payloads with
Syscoin Core's optional burn and fee controls:

```json
{
  "hex": "<raw transaction hex>",
  "maxfeerate": "0.10",
  "maxburnamount": "150"
}
```

The same options are accepted as query/form fields on send endpoints and as
WebSocket fields on `sendTransaction`:

```json
{
  "id": "1",
  "method": "sendTransaction",
  "params": {
    "hex": "<raw transaction hex>",
    "maxfeerate": "0.10",
    "maxburnamount": "150"
  }
}
```

`maxburnamount` is required for transactions that intentionally burn SYS, such
as governance proposal collateral. If omitted, Syscoin Core's default burn
allowance is used.

## Validation

For basic RPC, sync and HTTP connectivity checks on `syscoin` and
`syscoin_testnet`, use Syscoin Core 5.1+ with `txindex=1`, ZMQ hashblock and
hashtx enabled, and the generated `blockchaincfg.json` for the matching network.

The managed backend packages set `zmqpubnevm` on loopback to port `38111`
for mainnet and `48111` for Tanenbaum. Core passes this endpoint to the
Sysgeth instance it starts. The default port `1111` conflicts when both
networks run on the same host. For existing installations with a retained
configuration, check the active network section and restart the corresponding
Core service after applying the new setting. External RPC nodes keep their
own configuration. These ports are separate from the Blockbook hash feeds.

Both backend packages currently install Syscoin Core 5.1.3. That release
omits `p2mr` from `getblockchaininfo`, so Blockbook omits `backend.p2mr` from
`GET /api/`. A missing snapshot means the next block's payment rules are unknown.

To validate P2MR, connect Blockbook to a Core node that reports those rules.
On each network, check `backend.p2mr` at the same tip as Core. Verify the
network's `genesisHash`, confirm `nextBlockHeight` equals `backend.blocks + 1`
and compare `shrincsPaymentActive` with Core. When active, expect
`preparationActive` to be true and `paymentSignatureSuite` to be
`shrincs-sha256-v1`.

Before updating the packages, verify that the official Core release provides
these fields. Update the backend version, archive URLs and SHA-256 checksums
for amd64 and arm64 together in [syscoin.json](../configs/coins/syscoin.json)
and [syscoin_testnet.json](../configs/coins/syscoin_testnet.json).
