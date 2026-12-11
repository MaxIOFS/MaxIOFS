package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/maxiofs/maxiofs/internal/erasure"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/sirupsen/logrus"
)

// heldBytes is what a node holding write v keeps of it: the whole data, or
// one shard of it.
func heldBytes(v object.ObjectVersion) int64 {
	if layout, ok := v.Object.Erasure(); ok {
		return layout.ShardSize(object.CutSize(&v.Object))
	}
	return v.Size
}

// isSharded reports whether the data of write v is cut in shards.
func isSharded(v object.ObjectVersion) bool {
	_, ok := v.Object.Erasure()
	return ok
}

// shardNodes are the nodes the shards of a write of class go to: the nodes
// that take data in the class, then those of other classes; this node first
// among those it is in, then the least full first.
func (r *placementRepair) shardNodes(class string) []*Node {
	var nodes []*Node
	if n, ok := r.nodes[r.localID]; ok && n.TakesData() {
		nodes = append(nodes, n)
	}
	nodes = append(nodes, r.candidates...)
	r.view.sortForClass(nodes, class)
	return nodes
}

// livingHolders are the nodes write v names that are neither dead nor gone.
func (r *placementRepair) livingHolders(v object.ObjectVersion) []string {
	var living []string
	for _, id := range v.Locations {
		if n, ok := r.nodes[id]; ok && n.HealthStatus != HealthStatusDead {
			living = append(living, id)
		}
	}
	return living
}

// repairShards repairs a write kept in shards, or to be: whole copies are cut
// in shards and shards joined in whole copies as the protection of its class
// asks, the shards of dead, removed or drained nodes are made again on other
// nodes and those of nodes of another class on nodes of its own, and shards
// that no longer fit the cluster are cut again. The first of the write's
// living holders acts. It reports whether this node still holds the write.
func (r *placementRepair) repairShards(ctx context.Context, bucket, key string, v object.ObjectVersion, target dataTarget) (bool, error) {
	living := r.livingHolders(v)
	if len(living) == 0 || slices.Min(living) != r.localID {
		return true, nil
	}
	layout, sharded := v.Object.Erasure()
	switch {
	case !sharded:
		return r.cutInShards(ctx, bucket, key, v, target.layout)
	case !target.sharded():
		return r.joinShards(ctx, bucket, key, v, target.copies)
	}
	return r.mendShards(ctx, bucket, key, v, layout, target.layout)
}

// fit is layout with fewer data shards when fewer nodes take data; ok is
// false when they are too few for shards.
func fit(layout erasure.Layout, nodes int) (erasure.Layout, bool) {
	if nodes < layout.Width() {
		layout.Data = nodes - layout.Parity
	}
	return layout, layout.Data >= 2
}

// cutInShards cuts a write kept in whole copies, one of them here, in the
// shards of layout. Too few nodes for shards keep the copies.
func (r *placementRepair) cutInShards(ctx context.Context, bucket, key string, v object.ObjectVersion, layout erasure.Layout) (bool, error) {
	if held, err := r.writer.HoldsData(ctx, bucket, key, v.VersionID); err != nil || !held {
		return err != nil, err
	}
	nodes := r.shardNodes(r.view.of(v.StorageClass))
	layout, ok := fit(layout, len(nodes))
	if !ok {
		return r.repairCopies(ctx, bucket, key, v, layout.Parity+1)
	}
	data, err := r.ha.openHeld(ctx, &v.Object)
	if errors.Is(err, errSuperseded) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	defer data.Close()
	return r.placeShards(ctx, bucket, key, v, data, layout, nodes[:layout.Width()])
}

// placeShards stages the shards data gives of write v on nodes, then tells
// every node they hold it. Short of a shard nothing changes.
func (r *placementRepair) placeShards(ctx context.Context, bucket, key string, v object.ObjectVersion, data io.Reader, layout erasure.Layout, nodes []*Node) (bool, error) {
	gen := v.LocationsGen + 1
	errs := r.ha.stageShards(ctx, r.client, &v.Object, data, layout, nodes, gen, r.localID)
	if err := errors.Join(errs...); err != nil {
		r.ha.dropStaged(ctx, r.client, r.localID, withLayout(&v.Object, layout, nodeIDs(nodes), gen), nodes, errs)
		return true, fmt.Errorf("cut %s/%s in shards: %w", bucket, key, err)
	}
	locations := nodeIDs(nodes)
	change := locationsChange(v, locations, gen)
	change.Layout = layout
	if err := r.ha.SetLocations(ctx, bucket, key, change); err != nil {
		return true, err
	}
	return slices.Contains(locations, r.localID), nil
}

// joinShards keeps a write cut in shards in copies whole copies on the nodes
// that take data, those of its class first, this node first among those it
// is in.
func (r *placementRepair) joinShards(ctx context.Context, bucket, key string, v object.ObjectVersion, copies int) (bool, error) {
	gen, locations := v.LocationsGen, []string(nil)
	var errs error
	for _, n := range r.shardNodes(r.view.of(v.StorageClass)) {
		if len(locations) >= copies {
			break
		}
		data, err := r.ha.openShards(ctx, &v.Object)
		if err != nil {
			return true, err
		}
		gen++
		named := append(slices.Clone(locations), n.ID)
		// A write encrypted with a customer key is joined as stored, sent to
		// each node this one too.
		switch {
		case v.Object.CustomerEncrypted():
			err = sendStoredCopyOf(ctx, r.client, n, r.localID, bucket, key, &v.Object, data, &newLocations{gen: gen, locations: named})
		case n.ID == r.localID:
			err = r.ha.storeCopyHere(ctx, &v.Object, data, gen, named)
		default:
			err = sendCopyOf(ctx, r.client, n, r.localID, bucket, key, &v.Object, data, &newLocations{gen: gen, locations: named})
		}
		data.Close()
		if err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{"node_id": n.ID, "bucket": bucket, "key": key}).
				Warn("HASyncWorker: a whole copy of a write in shards was not made on a node")
			errs = errors.Join(errs, err)
			continue
		}
		locations = named
	}
	if len(locations) == 0 {
		return true, errs
	}
	if err := r.ha.SetLocations(ctx, bucket, key, locationsChange(v, locations, gen+1)); err != nil {
		return true, err
	}
	return slices.Contains(locations, r.localID), nil
}

// mendShards makes the shards of dead, removed or drained holders again on
// nodes holding none of the write, those of the write's class first, and
// moves those of holders of another class to nodes of its own; it cuts the
// write again when its layout no longer fits the nodes.
func (r *placementRepair) mendShards(ctx context.Context, bucket, key string, v object.ObjectVersion, layout, target erasure.Layout) (bool, error) {
	class := r.view.of(v.StorageClass)
	replaced, elsewhere, staying := r.shardHolders(v.Locations, class)
	nodes := r.shardNodes(class)
	var free []*Node
	for _, n := range nodes {
		if !slices.Contains(v.Locations, n.ID) {
			free = append(free, n)
		}
	}
	wider, _ := fit(target, len(nodes))
	if layout.Parity < target.Parity || staying+len(free) < layout.Width() || layout.Data < wider.Data {
		return r.recutShards(ctx, bucket, key, v, target)
	}
	want := r.shardTakers(replaced, elsewhere, free, class)
	if len(want) == 0 {
		return true, nil
	}
	locations, _, err := r.moveShardsTo(ctx, bucket, key, v, layout, want, "HASyncWorker: a shard was not made again on a node")
	if locations == nil {
		return true, err
	}
	return slices.Contains(locations, r.localID), err
}

// shardHolders sorts the holders of a write's shards by position: those whose
// shard is made again elsewhere (removed, dead or drained), and those of
// another class. It counts the holders that stay.
func (r *placementRepair) shardHolders(locations []string, class string) (replaced, elsewhere []int, staying int) {
	for i, id := range locations {
		n, ok := r.nodes[id]
		switch {
		case !ok || n.HealthStatus == HealthStatusDead, n.Drained:
			replaced = append(replaced, i)
		case r.view.node(n) != class:
			elsewhere = append(elsewhere, i)
			staying++
		default:
			staying++
		}
	}
	return replaced, elsewhere, staying
}

// shardTakers gives free nodes, in order, to the replaced shards, then to
// those held in another class.
func (r *placementRepair) shardTakers(replaced, elsewhere []int, free []*Node, class string) map[int]*Node {
	want := make(map[int]*Node)
	for _, i := range replaced {
		if len(free) == 0 {
			// A drained holder keeps its shard until a node takes it.
			break
		}
		want[i], free = free[0], free[1:]
	}
	// A holder of another class keeps its shard until a node of the class
	// takes it.
	for _, i := range elsewhere {
		if len(free) == 0 || r.view.node(free[0]) != class {
			break
		}
		want[i], free = free[0], free[1:]
	}
	return want
}

// moveShardsTo makes the shards of want on their new nodes; a shard not made
// stays where it is, and failed is what is logged of it. It records the nodes
// that hold the shards and gives them, nil when none changed, and how many
// shards moved.
func (r *placementRepair) moveShardsTo(ctx context.Context, bucket, key string, v object.ObjectVersion, layout erasure.Layout, want map[int]*Node, failed string) ([]string, int, error) {
	gen := v.LocationsGen + 1
	locations := slices.Clone(v.Locations)
	moved := 0
	var errs error
	for i, err := range r.moveShards(ctx, &v.Object, want, gen) {
		if err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{"node_id": want[i].ID, "bucket": bucket, "key": key, "shard": i}).
				Warn(failed)
			errs = errors.Join(errs, err)
			continue
		}
		locations[i] = want[i].ID
		moved++
	}
	if slices.Equal(locations, v.Locations) {
		return nil, moved, errs
	}
	change := locationsChange(v, locations, gen)
	change.Layout = layout
	if err := r.ha.SetLocations(ctx, bucket, key, change); err != nil {
		return nil, moved, errors.Join(errs, err)
	}
	return locations, moved, errs
}

// recutShards cuts a write in shards again by target, over the nodes that
// take data, those of its class first; too few of them for shards keep it in
// whole copies.
func (r *placementRepair) recutShards(ctx context.Context, bucket, key string, v object.ObjectVersion, target erasure.Layout) (bool, error) {
	nodes := r.shardNodes(r.view.of(v.StorageClass))
	layout, ok := fit(target, len(nodes))
	if !ok {
		return r.joinShards(ctx, bucket, key, v, target.Parity+1)
	}
	data, err := r.ha.openShards(ctx, &v.Object)
	if err != nil {
		return true, err
	}
	defer data.Close()
	return r.placeShards(ctx, bucket, key, v, data, layout, assignShards(nodes[:layout.Width()], v.Locations))
}

// assignShards orders nodes so that none is given the index it holds a shard
// of in current: a shard cut again never replaces one in use.
func assignShards(nodes []*Node, current []string) []*Node {
	order := make([]*Node, len(nodes))
	used := make([]bool, len(nodes))
	var place func(pos int) bool
	place = func(pos int) bool {
		if pos == len(order) {
			return true
		}
		for i, n := range nodes {
			if used[i] || (pos < len(current) && current[pos] == n.ID) {
				continue
			}
			used[i], order[pos] = true, n
			if place(pos + 1) {
				return true
			}
			used[i] = false
		}
		return false
	}
	if place(0) {
		return order
	}
	return nodes
}

// moveShards puts each shard of want on its new node for the placement gen:
// copied from a holder still in service, drained or of another class, made
// again from the other shards otherwise. It returns each shard's error.
func (r *placementRepair) moveShards(ctx context.Context, obj *object.Object, want map[int]*Node, gen int64) map[int]error {
	errs := make(map[int]error, len(want))
	rebuild := make(map[int]*Node)
	for _, i := range slices.Sorted(maps.Keys(want)) {
		if from, ok := r.nodes[obj.Locations[i]]; ok && from.InService() {
			err := r.copyShard(ctx, obj, i, from, want[i], gen)
			if err == nil {
				errs[i] = nil
				continue
			}
			logrus.WithError(err).WithFields(logrus.Fields{"node_id": from.ID, "bucket": obj.Bucket, "key": obj.Key, "shard": i}).
				Debug("HASyncWorker: a shard not copied from its node is made again from the others")
		}
		rebuild[i] = want[i]
	}
	if len(rebuild) > 0 {
		maps.Copy(errs, r.ha.rebuildShards(ctx, r.client, obj, rebuild, gen, r.localID))
	}
	return errs
}

// copyShard copies shard i of obj from the node holding it to node to, for
// the placement gen.
func (r *placementRepair) copyShard(ctx context.Context, obj *object.Object, i int, from, to *Node, gen int64) error {
	store, ok := ShardStoreOf(r.objects)
	if !ok {
		return fmt.Errorf("this node keeps no shards")
	}
	info := object.ShardOf(obj, i, obj.LocationsGen)
	var src io.ReadCloser
	var err error
	if from.ID == r.localID {
		src, err = store.OpenShard(ctx, info, 0)
	} else {
		src, err = readShardFrom(ctx, r.client, from, r.localID, info, 0)
	}
	if err != nil {
		return err
	}
	defer src.Close()
	moved := slices.Clone(obj.Locations)
	moved[i] = to.ID
	layout, _ := obj.Erasure()
	dst := object.ShardOf(withLayout(obj, layout, moved, gen), i, gen)
	if to.ID == r.localID {
		return store.PutShard(ctx, dst, src)
	}
	return sendShard(ctx, r.client, to, r.localID, dst, src)
}
