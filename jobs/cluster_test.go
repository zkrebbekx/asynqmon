package jobs

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	. "github.com/smartystreets/goconvey/convey"
)

// keySlot is the Redis Cluster slot of key: CRC16-XMODEM of the hash tag
// (or of the whole key when it has no tag) modulo 16384.
func keySlot(key string) uint16 {
	if s := strings.IndexByte(key, '{'); s >= 0 {
		if e := strings.IndexByte(key[s+1:], '}'); e > 0 {
			key = key[s+1 : s+1+e]
		}
	}
	var crc uint16
	for i := 0; i < len(key); i++ {
		crc ^= uint16(key[i]) << 8
		for b := 0; b < 8; b++ {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc % 16384
}

func TestKeyLayout(t *testing.T) {
	Convey("Given the two key layouts", t, func() {
		id := "jb_1787725078281_430b4baa"

		Convey("When the layout is standalone", func() {
			k := keyLayout{}

			Convey("Then the keys are unchanged, so existing jobs stay readable", func() {
				So(k.job(id), ShouldEqual, "asynqmon:jobs:"+id)
				So(k.lease(id), ShouldEqual, "asynqmon:jobs:"+id+":lease")
			})
		})

		Convey("When the layout is cluster", func() {
			k := keyLayout{cluster: true}

			Convey("Then the id is the hash tag", func() {
				So(k.job(id), ShouldEqual, "asynqmon:jobs:{"+id+"}")
				So(k.candidates(id), ShouldEqual, "asynqmon:jobs:{"+id+"}:candidates")
			})

			Convey("Then every per-job key hashes to one slot", func() {
				slot := keySlot(k.job(id))
				for _, key := range []string{k.candidates(id), k.sample(id), k.failures(id), k.lease(id)} {
					So(keySlot(key), ShouldEqual, slot)
				}
			})
		})
	})
}

func TestKeySlotMatchesRedis(t *testing.T) {
	Convey("Given the slot examples from the Redis Cluster specification", t, func() {
		Convey("When the slot is computed", func() {
			Convey("Then it matches Redis", func() {
				So(keySlot("123456789"), ShouldEqual, 0x31C3%16384)
				So(keySlot("{user1000}.following"), ShouldEqual, keySlot("user1000"))
				So(keySlot("foo{bar}{zap}"), ShouldEqual, keySlot("bar"))
				So(keySlot("foo{{bar}}zap"), ShouldEqual, keySlot("{bar"))
			})
		})
	})
}

// clusterTestClient connects to the Redis Cluster in
// ASYNQMON_TEST_REDIS_CLUSTER_ADDRS (comma-separated host:port) and skips the
// test when it is unset.
func clusterTestClient(t *testing.T) (*redis.ClusterClient, []string) {
	t.Helper()
	addrs := os.Getenv("ASYNQMON_TEST_REDIS_CLUSTER_ADDRS")
	if addrs == "" {
		t.Skip("skipping: ASYNQMON_TEST_REDIS_CLUSTER_ADDRS is not set")
	}
	rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: strings.Split(addrs, ",")})
	ctx := context.Background()
	if err := rc.Ping(ctx).Err(); err != nil {
		rc.Close()
		t.Fatalf("redis cluster not available on %s: %v", addrs, err)
	}
	if err := rc.ForEachMaster(ctx, func(ctx context.Context, c *redis.Client) error {
		return c.FlushDB(ctx).Err()
	}); err != nil {
		rc.Close()
		t.Fatalf("flushing cluster: %v", err)
	}
	t.Cleanup(func() { rc.Close() })
	return rc, strings.Split(addrs, ",")
}

func TestStoreOnCluster(t *testing.T) {
	rc, _ := clusterTestClient(t)
	ctx := context.Background()

	Convey("Given a job store on Redis Cluster", t, func() {
		store := NewStore(rc)
		So(store.keys.cluster, ShouldBeTrue)

		j := &Job{
			ID:        NewJobID(),
			Verb:      VerbArchive,
			Scope:     Scope{Queue: "clusterq", State: "pending"},
			Phase:     PhasePreview,
			State:     StatePreviewing,
			CreatedAt: time.Now(),
		}

		Convey("When a job is created, claimed and given a progress batch", func() {
			So(store.Create(ctx, j), ShouldBeNil)
			token, err := store.Claim(ctx, j.ID, "inst-1", time.Minute)
			So(err, ShouldBeNil)
			So(token, ShouldBeGreaterThan, 0)
			ok, err := store.WriteProgress(ctx, j.ID, token, ProgressWrite{
				Fields:     map[string]string{"scanned": "1"},
				Candidates: []string{"clusterq" + candidateSep + "task-1"},
				Sample:     []SampleRow{{ID: "task-1", Queue: "clusterq"}},
				Failures:   []ItemFailure{{Queue: "clusterq", ID: "task-1", Error: "boom"}},
			})

			Convey("Then every multi-key script runs without CROSSSLOT", func() {
				So(err, ShouldBeNil)
				So(ok, ShouldBeTrue)
			})

			Convey("Then the job is listed and its artifacts read back", func() {
				jobs, err := store.List(ctx, 10)
				So(err, ShouldBeNil)
				ids := make([]string, 0, len(jobs))
				for _, listed := range jobs {
					ids = append(ids, listed.ID)
				}
				So(ids, ShouldContain, j.ID)

				n, err := store.CandidateCount(ctx, j.ID)
				So(err, ShouldBeNil)
				So(n, ShouldEqual, 1)
				sample, err := store.Sample(ctx, j.ID)
				So(err, ShouldBeNil)
				So(len(sample), ShouldEqual, 1)
				failures, total, err := store.Failures(ctx, j.ID, 0, 10)
				So(err, ShouldBeNil)
				So(total, ShouldEqual, 1)
				So(failures[0].Error, ShouldEqual, "boom")
			})

			Convey("Then a cancel request and a release succeed", func() {
				got, err := store.RequestCancel(ctx, j.ID)
				So(err, ShouldBeNil)
				So(got.ID, ShouldEqual, j.ID)
				So(store.ReleaseClaim(ctx, j.ID, "inst-1"), ShouldBeNil)
			})
		})
	})
}

func TestExecuteOnCluster(t *testing.T) {
	rc, addrs := clusterTestClient(t)
	ctx := context.Background()
	opt := asynq.RedisClusterClientOpt{Addrs: addrs}
	client := asynq.NewClient(opt)
	insp := asynq.NewInspector(opt)
	t.Cleanup(func() { client.Close(); insp.Close() })

	r, j, cs, token := seedExecutableJob(t, rc, insp, client, "jq_cluster", 3)
	r.execute(ctx, j, token, cs)
	final, err := r.store.Get(ctx, j.ID)
	if err != nil {
		t.Fatalf("loading job: %v", err)
	}

	Convey("Given an archive job over three pending tasks on Redis Cluster", t, func() {
		Convey("When the runner executes it", func() {
			Convey("Then every task is archived and the job finishes", func() {
				So(final.Counts.Acted, ShouldEqual, int64(3))
				So(final.Counts.Failed, ShouldEqual, int64(0))
				So(final.State, ShouldEqual, StateDone)
				archived, err := insp.ListArchivedTasks("jq_cluster")
				So(err, ShouldBeNil)
				So(len(archived), ShouldEqual, 3)
			})
		})
	})
}
