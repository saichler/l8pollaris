/*
 * © 2025 Sharon Aicler (saichler@gmail.com)
 *
 * Layer 8 Ecosystem is licensed under the Apache License, Version 2.0.
 * You may obtain a copy of the License at:
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package tests

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/saichler/l8bus/go/overlay/vnic"
	"github.com/saichler/l8pollaris/go/pollaris/targets"
	"github.com/saichler/l8pollaris/go/types/l8tpollaris"
	"github.com/saichler/l8test/go/infra/t_resources"
	"github.com/saichler/l8types/go/ifs"
	"github.com/saichler/probler/go/prob/common"
)

// cycles is long enough for a few syncs, to show that they change nothing.
const cycles = time.Second * 5

// syncEnv is one scenario, with its own collectors and targets.
type syncEnv struct {
	*polling
	t       *testing.T
	client  ifs.IVNic
	service string
	area    byte
	links   string
	run     int64
	ids     []string
}

func newSyncEnv(t *testing.T, client ifs.IVNic, area byte) *syncEnv {
	return &syncEnv{polling: &polling{starts: make(map[string]int)}, t: t, client: client, service: syncService,
		area: area, links: fmt.Sprintf("sync-%d", area), run: time.Now().UnixNano()}
}

func (this *syncEnv) collector(replica string, silent bool, running ...string) *fakeCollector {
	return this.newCollector(this.t, this.service, this.area, replica, silent, running...)
}

func (this *syncEnv) id(i int) string {
	return fmt.Sprintf("%s-%d-%03d", this.links, this.run, i)
}

func (this *syncEnv) target(i int, state l8tpollaris.L8PTargetState, typ l8tpollaris.L8PTargetType) *l8tpollaris.L8PTarget {
	id := this.id(i)
	config := &l8tpollaris.L8PHostProtocol{Protocol: l8tpollaris.L8PProtocol_L8PRESTAPI, Addr: id, Port: 1}
	host := &l8tpollaris.L8PHost{HostId: id, Configs: map[int32]*l8tpollaris.L8PHostProtocol{int32(config.Protocol): config}}
	return &l8tpollaris.L8PTarget{TargetId: id, LinksId: this.links, State: state, InventoryType: typ,
		Hosts: map[string]*l8tpollaris.L8PHost{id: host}}
}

// send sends a message to the Targets service, as the web server does.
func (this *syncEnv) send(action ifs.Action, message interface{}) {
	this.t.Helper()
	resp := this.client.LeaderRequest(targets.ServiceName, targets.ServiceArea, action, message, 15)
	if resp.Error() != nil {
		this.t.Fatal(action, ": ", resp.Error())
	}
}

// add adds more targets, all in one message.
func (this *syncEnv) add(count int, state l8tpollaris.L8PTargetState, typ l8tpollaris.L8PTargetType) {
	this.t.Helper()
	list := &l8tpollaris.L8PTargetList{}
	for i := 0; i < count; i++ {
		target := this.target(len(this.ids), state, typ)
		this.ids = append(this.ids, target.TargetId)
		list.List = append(list.List, target)
	}
	this.send(ifs.POST, list)
}

// wait waits until the check, which is called with the lock, returns "".
func (this *syncEnv) wait(when string, check func() string) {
	this.t.Helper()
	problem := ""
	for deadline := time.Now().Add(time.Second * 15); time.Now().Before(deadline); time.Sleep(time.Millisecond * 50) {
		this.mtx.Lock()
		problem = check()
		this.mtx.Unlock()
		if problem == "" {
			return
		}
	}
	this.t.Fatalf("%s: %s", when, problem)
}

// sizes waits until the collectors run this many targets each.
func (this *syncEnv) sizes(when string, sizes map[*fakeCollector]int) {
	this.t.Helper()
	this.wait(when, func() string {
		for node, size := range sizes {
			if len(node.running) != size {
				return fmt.Sprintf("replica %s runs %d targets, expected %d", node.replica, len(node.running), size)
			}
		}
		return ""
	})
}

// where returns which replica runs each target, and how many starts there were.
func (this *syncEnv) where() (map[string]string, map[string]int) {
	this.mtx.Lock()
	defer this.mtx.Unlock()
	owners, starts := make(map[string]string), make(map[string]int)
	for _, node := range this.nodes {
		for id := range node.running {
			owners[id] += node.replica
		}
	}
	for id, count := range this.starts {
		starts[id] = count
	}
	return owners, starts
}

// stable fails if a few more syncs change anything.
func (this *syncEnv) stable(when string) {
	this.t.Helper()
	owners, starts := this.where()
	time.Sleep(cycles)
	owners2, starts2 := this.where()
	if !reflect.DeepEqual(owners, owners2) || !reflect.DeepEqual(starts, starts2) {
		this.t.Fatalf("%s: the targets moved or restarted:\n%v %v\n%v %v", when, owners, starts, owners2, starts2)
	}
	this.once(when)
}

// once fails if a target was ever polled by two collectors at the same time.
func (this *syncEnv) once(when string) {
	this.t.Helper()
	this.mtx.Lock()
	defer this.mtx.Unlock()
	if len(this.twice) > 0 {
		this.t.Fatalf("%s: polled twice: %v", when, this.twice)
	}
}

const (
	up      = l8tpollaris.L8PTargetState_Up
	down    = l8tpollaris.L8PTargetState_Down
	network = l8tpollaris.L8PTargetType_Network_Device
)

// TestTargetSync posts targets to the Targets service, and checks what the
// collectors are told to poll. The scenarios run at the same time.
func TestTargetSync(t *testing.T) {
	nic := topo.VnicByVnetNum(2, 2)
	client := topo.VnicByVnetNum(3, 1)
	client.Resources().Registry().Register(&l8tpollaris.L8PTargetList{})
	client.Resources().Registry().Register(&l8tpollaris.TargetAction{})
	activateTargets(nic)

	restart := newSyncEnv(t, client, 109)
	first, second := restart.collector("0", false), restart.collector("1", false)

	t.Run("Scenarios", func(t *testing.T) {
		for i, scenario := range []struct {
			name string
			run  func(env *syncEnv)
		}{{"OneMessagePerCollector", oneMessage}, {"CrashedCollector", crashed}, {"LateCollectors", late},
			{"SilentCollector", silent}, {"PolledTwice", polledTwice}, {"DownAndUp", downAndUp}, {"AdCon", adCon}} {
			t.Run(scenario.name, func(t *testing.T) {
				t.Parallel()
				scenario.run(newSyncEnv(t, client, byte(100+i)))
			})
		}
	})

	// A new Targets service learns what the collectors run, and changes nothing.
	restart.add(9, up, network)
	restart.wait("before the restart", func() string {
		if n := len(first.running) + len(second.running); n != 9 {
			return fmt.Sprintf("%d targets are running", n)
		}
		return ""
	})
	owners, starts := restart.where()
	nic.Shutdown()
	resources, _ := t_resources.CreateResources(30000, 49, ifs.Error_Level)
	newNic := vnic.NewVirtualNetworkInterface(resources, nil)
	newNic.Start()
	newNic.WaitForConnection()
	restart.mtx.Lock()
	first.lists, second.lists = 0, 0
	restart.mtx.Unlock()
	targets.Activate("admin", "admin", newNic)
	restart.wait("after the restart", func() string {
		if first.lists < 2 || second.lists < 2 {
			return "the new Targets service did not send lists"
		}
		return ""
	})
	owners2, starts2 := restart.where()
	if !reflect.DeepEqual(owners, owners2) || !reflect.DeepEqual(starts, starts2) || first.releases+second.releases > 0 {
		t.Fatalf("a restart of Targets changed the polling:\n%v %v\n%v %v", owners, starts, owners2, starts2)
	}
}

func oneMessage(env *syncEnv) {
	a, b, c := env.collector("0", false), env.collector("1", false), env.collector("2", false)
	noReplica := env.collector("", false)
	time.Sleep(cycles / 2) // the collectors are known before the targets
	env.add(30, up, network)
	env.sizes("after 30 targets", map[*fakeCollector]int{a: 10, b: 10, c: 10, noReplica: 0})
	env.mtx.Lock()
	for _, node := range []*fakeCollector{a, b, c} {
		// The periodic sync may already have sent the list again.
		if node.lists > 2 || node.firstSize != 10 || node.lastSize != 10 || node.singles != 0 {
			env.t.Errorf("replica %s got %d lists, the first of %d and the last of %d targets, and %d single targets",
				node.replica, node.lists, node.firstSize, node.lastSize, node.singles)
		}
	}
	env.mtx.Unlock()
	env.stable("repeated lists")
	env.mtx.Lock()
	defer env.mtx.Unlock()
	if a.lists < 2 || a.lastSize != 10 {
		env.t.Errorf("expected the full list again, got %d lists, the last of %d targets", a.lists, a.lastSize)
	}
	if noReplica.lists != 0 {
		env.t.Error("a collector without a replica number got targets")
	}
}

func crashed(env *syncEnv) {
	a, b := env.collector("0", false), env.collector("1", false)
	time.Sleep(cycles / 2)
	env.add(10, up, network)
	env.sizes("before the crash", map[*fakeCollector]int{a: 5, b: 5})
	owners, _ := env.where()
	b.crash()
	env.stable("while the collector is down") // its targets wait for it
	env.sizes("while the collector is down", map[*fakeCollector]int{a: 5})
	again := env.collector("1", false)
	env.sizes("after the crash", map[*fakeCollector]int{a: 5, again: 5})
	if owners2, _ := env.where(); !reflect.DeepEqual(owners, owners2) {
		env.t.Fatalf("the targets moved: %v %v", owners, owners2)
	}
	env.stable("after the crash")
}

func late(env *syncEnv) {
	env.add(12, up, network)
	time.Sleep(cycles / 2) // syncs without any collector
	a := env.collector("0", false)
	env.sizes("the first collector", map[*fakeCollector]int{a: 12})
	b := env.collector("1", false)
	env.sizes("the second collector", map[*fakeCollector]int{a: 6, b: 6})
	c := env.collector("2", false)
	env.sizes("the third collector", map[*fakeCollector]int{a: 4, b: 4, c: 4})
	env.stable("after the moves")
}

func silent(env *syncEnv) {
	// The silent collector is running a target, which must not start elsewhere.
	a, quiet := env.collector("0", false), env.collector("1", true, env.id(0))
	time.Sleep(cycles / 2)
	env.add(4, up, network)
	time.Sleep(cycles)
	env.sizes("while it is silent", map[*fakeCollector]int{a: 0, quiet: 1})
	env.mtx.Lock()
	quiet.silent = false
	env.mtx.Unlock()
	env.sizes("when it answers", map[*fakeCollector]int{a: 2, quiet: 2})
	env.mtx.Lock()
	if !quiet.running[env.id(0)] {
		env.t.Error("the target moved from the collector that was running it")
	}
	env.mtx.Unlock()
	env.stable("when it answers")
}

func polledTwice(env *syncEnv) {
	a, b := env.collector("0", false, env.id(0), env.id(1)), env.collector("1", false, env.id(0), env.id(1))
	env.add(2, up, network)
	env.wait("two collectors with the same targets", func() string {
		if len(a.running)+len(b.running) != 2 {
			return fmt.Sprintf("they run %d and %d", len(a.running), len(b.running))
		}
		return ""
	})
	env.stable("after the release")
}

func downAndUp(env *syncEnv) {
	const typ = l8tpollaris.L8PTargetType_Vending_Machine // only this scenario has it
	a, b := env.collector("0", false), env.collector("1", false)
	time.Sleep(cycles / 2)
	env.add(6, down, typ)
	time.Sleep(cycles / 2)
	env.sizes("targets that are Down", map[*fakeCollector]int{a: 0, b: 0})

	all := func(state l8tpollaris.L8PTargetState) {
		env.send(ifs.POST, &l8tpollaris.TargetAction{ActionType: typ, ActionState: state})
	}
	all(up)
	env.sizes("start all", map[*fakeCollector]int{a: 3, b: 3})
	owners, _ := env.where()

	// One target, with PATCH and with PUT.
	for _, action := range []ifs.Action{ifs.PATCH, ifs.PUT} {
		target := env.target(0, down, typ)
		if action == ifs.PATCH {
			target = &l8tpollaris.L8PTarget{TargetId: env.id(0), State: down}
		}
		env.send(action, target)
		env.wait("one target Down", func() string {
			if n := len(a.running) + len(b.running); n != 5 || a.running[env.id(0)] || b.running[env.id(0)] {
				return fmt.Sprintf("%d targets are running", n)
			}
			return ""
		})
		env.stable("one target Down")
		target.State = up
		env.send(action, target)
		env.sizes("one target Up", map[*fakeCollector]int{a: 3, b: 3})
	}

	all(down)
	env.sizes("stop all", map[*fakeCollector]int{a: 0, b: 0})
	env.stable("stop all")
	all(up)
	env.sizes("start all again", map[*fakeCollector]int{a: 3, b: 3})
	if owners2, _ := env.where(); !reflect.DeepEqual(owners, owners2) {
		env.t.Fatalf("the targets moved: %v %v", owners, owners2)
	}
}

func adCon(env *syncEnv) {
	env.links = common.K8sC_Links_ID
	env.service, env.area = targets.Links.Collector(env.links)
	if env.service != common.AdControl_Service_Name {
		env.t.Fatal("unexpected collector service ", env.service)
	}
	a := env.collector("0", false)
	env.add(2, up, l8tpollaris.L8PTargetType_K8s_Cluster)
	env.sizes("admission control targets", map[*fakeCollector]int{a: 2})
}
