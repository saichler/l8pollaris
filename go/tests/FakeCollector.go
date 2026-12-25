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
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/saichler/l8bus/go/overlay/vnic"
	"github.com/saichler/l8pollaris/go/pollaris/targets"
	"github.com/saichler/l8pollaris/go/types/l8tpollaris"
	"github.com/saichler/l8srlz/go/serialize/object"
	"github.com/saichler/l8test/go/infra/t_resources"
	"github.com/saichler/l8types/go/ifs"
	"github.com/saichler/probler/go/prob/common"
)

const syncService = "CollSync"

// syncLinks sends the targets of each sync scenario to its own collector service
// area. The other links are those of probler.
type syncLinks struct {
	common.Links
}

func (this *syncLinks) Collector(linksId string) (string, byte) {
	area := byte(0)
	if n, _ := fmt.Sscanf(linksId, "sync-%d", &area); n == 1 {
		return syncService, area
	}
	return this.Links.Collector(linksId)
}

var activateOnce sync.Once

// activateTargets activates the Targets service once for all the tests, because
// two of them would share one database.
func activateTargets(nic ifs.IVNic) ifs.IServiceHandler {
	activateOnce.Do(func() { targets.Activate("admin", "admin", nic) })
	handler, ok := targets.Targets(nic)
	if !ok {
		panic("the Targets service is not active")
	}
	return handler
}

// polling is what all the collectors of one scenario are doing.
type polling struct {
	mtx    sync.Mutex
	twice  []string       // targets that were polled by two collectors at once
	starts map[string]int // target ID -> how many times it was started
	nodes  []*fakeCollector
}

// fakeCollector is a collector service that does not really poll. It follows the
// contract of the l8collector service, and records what it was asked to do.
type fakeCollector struct {
	polling   *polling
	replica   string
	nic       ifs.IVNic
	running   map[string]bool
	silent    bool // answers GET with an error
	lists     int  // how many lists it received
	firstSize int  // size of the first list
	lastSize  int  // size of the last list
	singles   int  // how many single Up targets it received
	releases  int  // how many targets it was asked to release
	stops     int  // how many running targets were stopped with Down
}

var fakeNics struct {
	sync.Mutex
	count int
}

// newCollector starts a collector node which is already running some targets.
func (this *polling) newCollector(t *testing.T, name string, area byte, replica string, silent bool, running ...string) *fakeCollector {
	fakeNics.Lock()
	fakeNics.count++
	number := 50 + fakeNics.count
	fakeNics.Unlock()
	resources, _ := t_resources.CreateResources(20000, number, ifs.Error_Level)
	resources.SysConfig().Replica = replica
	node := &fakeCollector{polling: this, replica: replica, silent: silent, running: make(map[string]bool)}
	for _, id := range running {
		node.running[id] = true
	}
	node.nic = vnic.NewVirtualNetworkInterface(resources, nil)
	node.nic.Resources().SysConfig().KeepAliveIntervalSeconds = 30
	node.nic.Start()
	node.nic.WaitForConnection()

	this.mtx.Lock()
	this.nodes = append(this.nodes, node)
	this.mtx.Unlock()
	sla := ifs.NewServiceLevelAgreement(&fakeCollectorService{}, name, area, false, nil)
	sla.SetArgs(node)
	if _, err := node.nic.Resources().Services().Activate(sla, node.nic); err != nil {
		t.Fatal(err)
	}
	return node
}

// crash stops the node. Its polling is gone.
func (this *fakeCollector) crash() {
	this.nic.Shutdown()
	this.polling.mtx.Lock()
	defer this.polling.mtx.Unlock()
	this.running = make(map[string]bool)
}

// start is called with the lock.
func (this *fakeCollector) start(target *l8tpollaris.L8PTarget) {
	if this.running[target.TargetId] || target.State != l8tpollaris.L8PTargetState_Up {
		return
	}
	for _, node := range this.polling.nodes {
		if node.running[target.TargetId] {
			this.polling.twice = append(this.polling.twice, target.TargetId)
		}
	}
	this.running[target.TargetId] = true
	this.polling.starts[target.TargetId]++
}

// fakeCollectorService is the service of a fakeCollector.
type fakeCollectorService struct {
	node *fakeCollector
}

func (this *fakeCollectorService) Activate(sla *ifs.ServiceLevelAgreement, nic ifs.IVNic) error {
	this.node = sla.Args()[0].(*fakeCollector)
	nic.Resources().Registry().Register(&l8tpollaris.L8PTarget{})
	nic.Resources().Registry().Register(&l8tpollaris.L8PTargetList{})
	return nil
}

func (this *fakeCollectorService) DeActivate() error { return nil }

func (this *fakeCollectorService) Post(pb ifs.IElements, nic ifs.IVNic) ifs.IElements {
	this.node.polling.mtx.Lock()
	defer this.node.polling.mtx.Unlock()
	switch message := pb.Element().(type) {
	case *l8tpollaris.L8PTargetList:
		if this.node.lists == 0 {
			this.node.firstSize = len(message.List)
		}
		this.node.lists++
		this.node.lastSize = len(message.List)
		for _, target := range message.List {
			this.node.start(target)
		}
	case *l8tpollaris.L8PTarget:
		if message.State == l8tpollaris.L8PTargetState_Up {
			this.node.singles++
			this.node.start(message)
		} else if this.node.running[message.TargetId] {
			this.node.stops++
			delete(this.node.running, message.TargetId)
		}
	}
	return object.New(nil, &l8tpollaris.L8PTargetList{})
}

func (this *fakeCollectorService) Delete(pb ifs.IElements, nic ifs.IVNic) ifs.IElements {
	this.node.polling.mtx.Lock()
	defer this.node.polling.mtx.Unlock()
	list, ok := pb.Element().(*l8tpollaris.L8PTargetList)
	if !ok {
		return object.New(errors.New("expected a target list"), nil)
	}
	for _, target := range list.List {
		this.node.releases++
		delete(this.node.running, target.TargetId)
	}
	return object.New(nil, &l8tpollaris.L8PTargetList{})
}

func (this *fakeCollectorService) Get(pb ifs.IElements, nic ifs.IVNic) ifs.IElements {
	this.node.polling.mtx.Lock()
	defer this.node.polling.mtx.Unlock()
	if this.node.silent {
		return object.NewError("not answering")
	}
	list := &l8tpollaris.L8PTargetList{}
	for id := range this.node.running {
		list.List = append(list.List, &l8tpollaris.L8PTarget{TargetId: id})
	}
	return object.New(nil, list)
}

func (this *fakeCollectorService) Put(ifs.IElements, ifs.IVNic) ifs.IElements   { return nil }
func (this *fakeCollectorService) Patch(ifs.IElements, ifs.IVNic) ifs.IElements { return nil }
func (this *fakeCollectorService) Failed(ifs.IElements, ifs.IVNic, *ifs.Message) ifs.IElements {
	return nil
}
func (this *fakeCollectorService) TransactionConfig() ifs.ITransactionConfig { return nil }
func (this *fakeCollectorService) WebService() ifs.IWebService               { return nil }
