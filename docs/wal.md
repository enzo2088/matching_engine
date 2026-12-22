# Write-Ahead Log: Rules and Actions

This document lists every rule the write-ahead log (WAL) follows and the action the system takes in each case. It covers the write path, the on-disk format, snapshots, recovery, and runtime failures.

Code: [`internal/wal`](../internal/wal) (format, append, replay, snapshots) and [`internal/sequencer`](../internal/sequencer) (when to log, when to apply, recovery).

## 1. Why the WAL exists

The order book lives only in memory. The WAL is the durable record that lets a restarted process rebuild that memory exactly. Two properties make this work:

- **Acknowledged means durable.** A command is written to the WAL before it changes the book, and the client gets a reply only after that. A crash can lose requests that were never answered. It cannot lose one that was.
- **Replay is exact.** Matching is deterministic. Replaying the same commands in the same order gives the same book, the same trades, and the same trade IDs.

## 2. What is logged

The WAL records **inputs** (commands), not outputs (trades). Trades are re-derived on replay.

| Request | Logged? | Gets a seq? | Result to the caller |
|---|---|---|---|
| Valid submit | Yes | Yes | Trades and the order's final state |
| Submit invalid on its own (bad side, type, or TIF; zero or negative price or quantity; market order with a price; market order with GTC or PostOnly) | No | No | Validation error; nothing changes |
| FOK submit that cannot fill in full | Yes | Yes | `engine.ErrFOKNotFillable`; book unchanged |
| PostOnly submit that would trade on arrival | Yes | Yes | `engine.ErrPostOnlyWouldTrade`; book unchanged |
| Cancel of a resting order | Yes | Yes | The cancelled order |
| Cancel of an order that is not resting (unknown, filled, already cancelled, market) | Yes | Yes | `engine.ErrOrderNotResting`; book unchanged |
| State read (`State`) | No | No | Copy of the current state |
| Snapshot request (`Snapshot`) | No (writes the snapshot file) | No | Error from writing the snapshot, if any |

**Rule:** a request is logged if its outcome depends on the book's state. A rejection that depends on the book is part of history, and replay must reach the same rejection. A request that would be rejected against any book is refused before sequencing. It never reaches the log.

Cancels are always logged. Whether the order is resting depends on the book, so the sequencer cannot check a cancel without applying it.

**Order IDs:** the sequencer assigns them. An order's ID equals the seq of its submit command. IDs are unique and increasing within a market and are never reused.

## 3. Write path (group commit)

One goroutine per market (the sequencer) is the only writer of that market's WAL and book. It handles each batch as follows:

| Step | Action |
|---|---|
| 1. Collect | Take one queued request, then up to `MaxBatch` (default 256) more without waiting. |
| 2. Validate and sequence | Reject requests that are invalid on their own (section 2). Give each remaining request the next seq. |
| 3. Append | Encode each command into the writer's buffer. Nothing is written to the file yet. |
| 4. Flush | Write the whole buffer in one `write` call. Under `SyncEveryBatch` (the default), then call `fsync`. |
| 5. Apply | Only if the flush succeeded, apply each command to the matcher in seq order. |
| 6. Reply | Answer each request with its result. |

State and snapshot requests inside a batch first commit the commands queued before them (steps 4–6). This way they see every earlier command applied.

**Sync policy:**

| Policy | Survives a process crash | Survives a power loss | Use |
|---|---|---|---|
| `SyncEveryBatch` | Yes | Yes | Default; production |
| `SyncNever` | Yes (data is in the OS page cache) | No | Benchmarks and tests |

Group commit spreads the cost of one `fsync` across every command in the batch. Under load, batches grow and the cost per command falls.

## 4. On-disk format

Each market has its own directory, `root/<market>/`, which contains:

- `wal.log`: append-only command log
- `snapshot.bin`: latest snapshot; may be absent
- `snapshot.bin.tmp`: exists only while a snapshot is being written

### WAL frame

```
length (4, uint32 LE) | crc32c (4, uint32 LE) | payload (length bytes)
```

The checksum is CRC-32C (Castagnoli) of the payload.

### Command payload

All integers are little-endian. Prices and quantities are stored as the raw `int64` of `fixed.Decimal`.

| Command | Layout | Size |
|---|---|---|
| Submit | kind(1)=1, seq(8), orderID(8), side(1), type(1), tif(1), price(8), quantity(8) | 36 bytes |
| Cancel | kind(1)=2, seq(8), orderID(8) | 17 bytes |

The largest frame is 8 + 36 = **44 bytes**. The torn-tail rule in section 6 relies on this.

### Snapshot

```
magic "MESNAP\x00\x01" (8) | marketLen (2) | market | seq (8) | lastTradeID (8) | count (4)
count × order: id(8) side(1) type(1) tif(1) price(8) quantity(8) remaining(8) seq(8)
crc32c (4) over everything before it
```

The last magic byte is the format version. Orders are stored in matching priority: bids first, then asks; best price first; oldest first within a price. Adding them to an empty book in that order rebuilds the same FIFO queues.

## 5. Snapshot rules

| Rule | Action |
|---|---|
| When | Only when `Snapshot()` is called. There is no automatic schedule yet. |
| Consistency | Taken inside the sequencer goroutine after every earlier command is applied, so it is an exact point in history: the state after `seq`. |
| Atomic write | Write `snapshot.bin.tmp` → `fsync` → rename it over `snapshot.bin` → `fsync` the directory. A crash leaves either the old snapshot or the new one, never a mix. |
| Write failure | `Snapshot()` returns the error. The sequencer keeps running, because the WAL still holds everything. |
| WAL after a snapshot | Not trimmed. Replay skips commands with `seq ≤ snapshot.seq`. |

## 6. Recovery rules

`sequencer.Open` rebuilds a market in this order:

1. Load the snapshot, if there is one.
2. Replay the WAL and apply the commands after the snapshot.
3. Open the WAL for appending.
4. Start the sequencer goroutine.

### 6.1 Snapshot

| Condition | Action |
|---|---|
| No snapshot file | Start from an empty book, seq 0, trade ID 0. |
| Valid snapshot | Re-add its orders in stored order. Restore seq and the last trade ID. |
| Checksum mismatch, truncated, or bad magic or version | **Fail `Open`** with `wal.ErrCorrupt`. |
| Snapshot belongs to another market | **Fail `Open`**. |
| An order the book rejects (for example, a duplicate ID or a non-positive remaining quantity) | **Fail `Open`**. |

### 6.2 Reading WAL frames

A **torn tail** is the damage a crash during a write can leave: part of the last frame, or zero bytes after the last complete frame. A torn write damages only the last frame, so the damaged region is always shorter than the largest frame (44 bytes).

| Condition at offset `off` | Action |
|---|---|
| No WAL file | Treat as an empty log. |
| Clean end of file at a frame boundary | Done. |
| Fewer than 8 header bytes remain | Torn tail: **truncate at `off`**. |
| Frame extends past the end of the file, and the bytes left (`size − off`) are ≤ 44 | Torn tail: **truncate at `off`**. |
| Length is 0 or above 64 KiB, and the frame would end inside the file | Truncate only if every byte from `off` to the end is zero. Otherwise **`ErrCorrupt`**. |
| Checksum fails on the **last** frame (it ends exactly at end of file, ≤ 44 bytes left) | Torn tail: **truncate at `off`**. |
| Checksum fails, and more frames follow | **`ErrCorrupt`**. The file is not changed. |
| Any bad frame, when every byte from `off` to the end of the file is zero | Torn tail (zero-filled): **truncate at `off`**. |
| Checksum passes but the payload does not decode (unknown kind, wrong size) | **`ErrCorrupt`**. The file is not changed. A valid checksum means the bytes were written on purpose, so this is a format mismatch or a bug, not a crash. |

After truncating, Replay calls `fsync` and reports the bytes removed in `RecoveryInfo.TruncatedBytes`.

**Why not always truncate at the first bad frame?** Some valid commands after a damaged frame may have been acknowledged. Truncating there would drop them silently. The engine fails instead and reports the offset, so a person can decide what to do.

### 6.3 Applying replayed commands

| Condition | Action |
|---|---|
| `seq ≤` the snapshot's seq | Skip (`RecoveryInfo.Skipped`). The snapshot already covers it. |
| `seq == last seq + 1` | Apply through `Sequencer.apply`, the same function live processing uses (`RecoveryInfo.Replayed`). |
| `seq > last seq + 1` (a gap) | **Fail `Open`**. Commands are missing, and guessing would produce a different history. |
| The engine rejects it (`ErrFOKNotFillable`, `ErrPostOnlyWouldTrade`, `ErrOrderNotResting`) | Normal. It was rejected the first time too. Continue. |
| A logged submit fails validation | **Fail `Open`**. Only valid orders are ever logged, so the log or the code is wrong. |
| Any other matcher error | **Fail `Open`**. |

After recovery, the state must equal the state before the crash, byte for byte (compared with `wal.EncodeSnapshot`). Seq and trade IDs continue from where they stopped.

## 7. Runtime failures

| Event | Action |
|---|---|
| WAL `write` or `fsync` fails | **Fail-stop:** nothing in that batch is applied. Every request in the batch, and every later one, gets `ErrStopped` wrapping the cause. |
| Encoding a command fails | Fail-stop, as above. |
| Matcher returns an unexpected error (not a rejection) | Fail-stop, as above. |
| Engine rejection (section 2) | Normal result. The sequencer keeps running. |
| Snapshot write fails | Return the error to the caller only. The sequencer keeps running. |
| `Close` | Finish the batch in progress. Answer queued requests with `ErrClosed`. Close the WAL file. |

**Why fail-stop:** after a failed write, the memory state and the disk may disagree. A partial frame may be on disk, and it is unknown which commands are durable. Only a restart, which truncates the torn tail and replays, can rebuild a state that matches the disk. Continuing could acknowledge commands that would not survive a crash.

## 8. Guarantees and limitations

**Guarantees:**

- An acknowledged command is in the WAL. Under `SyncEveryBatch`, it survives a power loss.
- Recovery gives the exact acknowledged state, byte for byte, with seq and trade IDs continuing.
- Recovery never silently drops a valid command. Any damage it does not recognize as a torn tail stops it with `ErrCorrupt`.
- Each market's WAL is independent. Damage to one market does not affect the others.

**Limitations (not yet handled):**

- **The WAL grows without bound.** It is not segmented or trimmed after a snapshot.
- **A corrupt snapshot fails recovery** instead of falling back to a full WAL replay, even though the untrimmed WAL could support that.
- **Out-of-order page writes.** A crash could persist a later page of a batch before an earlier one. That leaves non-zero garbage followed by frames. Replay reports this as `ErrCorrupt` and does not guess. No command in that batch was acknowledged, so an operator can safely truncate at the reported offset.
- **No format migration.** The snapshot carries a version byte. WAL frames do not, so changing the command layout needs a new file or a header.
- **No replication.** A standby could follow the WAL, but none is implemented.

## 9. Where each rule is tested

| Rule | Test |
|---|---|
| Command encoding round-trips; bad payloads are `ErrCorrupt` | `wal.TestCommandRoundTrip`, `TestDecodeCommandRejects` |
| Nothing reaches the file before `Flush` | `wal.TestBatchedFlushIsOneWrite` |
| Torn tail cut at every byte of the last frame is truncated, and the log accepts new appends | `wal.TestReplayTruncatesTornTail` |
| Zero tail is truncated | `wal.TestReplayTruncatesZeroTail` |
| Bad checksum or bad length on the last frame is a torn tail | `wal.TestReplayLastRecordBadChecksumIsTorn`, `TestReplayLastRecordBadLengthIsTorn` |
| Damage with frames after it is `ErrCorrupt`, file unchanged | `wal.TestReplayCorruptionInMiddle` |
| Any damaged or truncated snapshot byte is detected | `wal.TestSnapshotDetectsAnyDamage` |
| Validation rejections get no seq; engine rejections do | `sequencer.TestSubmitAndCancel` |
| State after recovery is byte-for-byte equal (WAL only, snapshot + WAL, torn last write) | `sequencer.TestRecoveryReproducesState`, `TestRecoveryFromSnapshotAndWAL`, `TestRecoveryAfterTornWrite` |
| Seq gap and wrong-market snapshot fail `Open` | `sequencer.TestRecoveryRejectsSeqGap`, `TestRecoveryRejectsSnapshotOfOtherMarket` |
| Concurrent clients get distinct, gapless seqs | `sequencer.TestConcurrentClients` |
| Markets recover independently | `sequencer.TestMarketsRunIndependently` |
| A WAL write failure causes fail-stop with no partial effect | `sequencer.TestFailStopOnWALError` |
