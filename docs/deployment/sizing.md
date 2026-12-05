# Sizing

What a node needs, and how much of a cluster's disk holds objects.

## One node

| Component | Minimum | Recommended |
|-----------|---------|-------------|
| CPU | 2 cores | 4 cores or more |
| RAM | 2 GB | 8 GB |
| Disk | 10 GB | SSD, sized for your data with room to grow |
| Network | 100 Mbps | 1 Gbps |

**CPU.** Every object is encrypted when written and decrypted when read, so
reads are bound by CPU before the disk. A core reads about 150 MiB/s of large
objects: 1,257 MiB/s on 8.6 cores in [Performance](../internals/performance.md).

**Memory.** Beyond what the server needs, memory is the metadata cache
(`metadata_cache_size_mb`, 256 MB by default). An object's entry takes about
500 to 800 bytes of it. A bucket listed often should fit in it: see
[Metadata Store Tuning](../reference/configuration.md#metadata-store-pebble-tuning).

**Disk.**

- The metadata (`{data_dir}/metadata/`) is read on every request: keep it on
  SSD.
- Writes stop at 99.5% of the disk (`507 InsufficientStorage`); reads and
  deletes keep working.
- The [daily integrity scan](../operations/integrity.md) reads all the data
  once a day. On several terabytes it takes hours, alongside normal traffic.

## A cluster

Every node holds the metadata of every object; size the metadata disk of each
node for the whole cluster. The data is held as the protection says.

| Protection | Nodes an object survives losing | Disk that holds objects |
|------------|---------------------------------|-------------------------|
| Factor 1 | 0 | All of it |
| Factor 2 | 1 | 1/2 |
| Factor 3 | 2 | 1/3 |
| Parity, 3 nodes (2+1) | 1 | 2/3 |
| Parity, 4 nodes (3+1) | 1 | 3/4 |
| Parity, 5 nodes (3+2) | 2 | 3/5 |
| Parity, 6 to 9 nodes (4+2 to 7+2) | 2 | 2/3 to 7/9 |
| Parity, 10 nodes or more (8+2) | 2 | 4/5 |

The figures are for nodes of equal size. Three nodes of 1 TB hold 2 TB of
objects with parity, 1.5 TB with a factor of 2, and 1 TB with a factor of 3.

- **Room while nodes are down.** With parity, a write made while nodes are
  down is cut in fewer shards, or kept in whole copies with fewer than three
  nodes. It takes more room until the copy repair cuts it again. Keep free
  space for it.
- **CPU with parity.** A write computes its parity shards. A read with a shard
  missing computes it from the others.
- **Storage classes.** Each class has its own nodes and protection: size each
  one as a cluster of its own. See [Cluster](cluster.md).
