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

package targets

import (
	"fmt"
	"sort"
	"sync"

	"github.com/saichler/l8bus/go/overlay/health"
	"github.com/saichler/l8pollaris/go/types/l8tpollaris"
	"github.com/saichler/l8types/go/ifs"
)

// collectorTimeout is how long, in seconds, a collector has to answer. It may be
// busy starting a list, and answers only when it is done.
const collectorTimeout = 30

// collectorService is a collector service name and area.
type collectorService struct {
	name string
	area byte
}

// collectorGroup knows the collectors of one service, and which of them polls
// each target. A collector is identified by its replica number, because a
// collector that restarts has the same number and a new UUID.
type collectorGroup struct {
	service collectorService
	vnic    ifs.IVNic
	owners  map[string]string // target ID -> replica. A replica that is down keeps its targets
	live    map[string]string // replica -> UUID, of the collectors that said what they are running
	silent  bool              // a collector is connected but did not say what it is running
	unnamed map[string]bool   // UUIDs of the collectors without a replica number
	joining bool              // a collector was seen without a replica number for the first time
}

func newCollectorGroup(service collectorService, vnic ifs.IVNic) *collectorGroup {
	return &collectorGroup{service: service, vnic: vnic, owners: make(map[string]string), live: make(map[string]string)}
}

// findCollectors updates the live collectors, and asks those that are new or came
// back what they are running.
func (this *collectorGroup) findCollectors() {
	r := this.vnic.Resources()
	connected := make(map[string][]string)
	unnamed := this.unnamed
	this.unnamed = make(map[string]bool)
	this.joining = false
	for uuid := range health.Participants(this.service.name, this.service.area, r) {
		hp := health.HealthOf(uuid, r)
		if hp == nil {
			continue
		}
		if hp.Replica == "" {
			this.unnamed[uuid] = true
			if !unnamed[uuid] {
				// The replica number arrives with the first keep alive, about a second
				// after the services, so look again before calling it an error.
				this.joining = true
				continue
			}
			r.Logger().Error("Targets sync: collector ", hp.Alias, " ", uuid,
				" has no replica number, so it gets no targets. It must run in a StatefulSet and call health.SetReplicaFromHostname")
			continue
		}
		connected[hp.Replica] = append(connected[hp.Replica], uuid)
	}

	known := this.live
	this.live = make(map[string]string)
	this.silent = false
	ask := make(map[string][]string)
	for replica, uuids := range connected {
		if len(uuids) == 1 && known[replica] == uuids[0] {
			this.live[replica] = uuids[0]
		} else {
			ask[replica] = uuids
		}
	}
	answers := this.askRunning(ask)
	for replica, uuids := range ask {
		sort.Strings(uuids)
		for _, uuid := range uuids {
			if _, ok := answers[uuid]; !ok {
				continue
			}
			if this.live[replica] != "" {
				r.Logger().Error("Targets sync: collectors ", this.live[replica], " and ", uuid, " are both replica ", replica)
				continue
			}
			this.live[replica] = uuid
		}
		if this.live[replica] == "" {
			this.silent = true
			r.Logger().Error("Targets sync: collector replica ", replica, " of ", this.service.name,
				" does not answer. New targets wait until it does")
		}
	}
	for _, replica := range this.replicas() {
		if running, ok := answers[this.live[replica]]; ok {
			this.learn(replica, running)
		}
	}
}

// askRunning asks the collectors, at the same time, which targets they are
// running. The result has only the collectors that answered, by UUID.
func (this *collectorGroup) askRunning(replicas map[string][]string) map[string][]string {
	answers := make(map[string][]string)
	mtx := sync.Mutex{}
	wg := sync.WaitGroup{}
	for _, uuids := range replicas {
		for _, uuid := range uuids {
			wg.Add(1)
			go func(uuid string) {
				defer wg.Done()
				list, err := this.requestList(uuid, ifs.GET, &l8tpollaris.L8PTargetList{})
				if err != nil {
					this.vnic.Resources().Logger().Error("Targets sync: ", err.Error())
					return
				}
				ids := make([]string, 0, len(list.List))
				for _, target := range list.List {
					ids = append(ids, target.TargetId)
				}
				mtx.Lock()
				defer mtx.Unlock()
				answers[uuid] = ids
			}(uuid)
		}
	}
	wg.Wait()
	return answers
}

func (this *collectorGroup) requestList(uuid string, action ifs.Action, list *l8tpollaris.L8PTargetList) (*l8tpollaris.L8PTargetList, error) {
	resp := this.vnic.Request(uuid, this.service.name, this.service.area, action, list, collectorTimeout)
	if resp == nil {
		return nil, fmt.Errorf("collector %s did not answer", uuid)
	}
	if resp.Error() != nil {
		return nil, fmt.Errorf("collector %s: %w", uuid, resp.Error())
	}
	result, ok := resp.Element().(*l8tpollaris.L8PTargetList)
	if !ok {
		return nil, fmt.Errorf("collector %s answered with a %T", uuid, resp.Element())
	}
	return result, nil
}

// learn records the targets a collector is already running, so they stay where
// they are. A target that another live collector owns is released by this one.
func (this *collectorGroup) learn(replica string, running []string) {
	extra := make([]string, 0)
	for _, id := range running {
		owner, owned := this.owners[id]
		if owned && owner != replica && this.live[owner] != "" {
			extra = append(extra, id)
			continue
		}
		this.owners[id] = replica
	}
	if len(extra) > 0 && !this.release(replica, extra) {
		delete(this.live, replica) // ask it again on the next sync
	}
}

// release makes a collector stop polling targets, without reporting the devices
// as down. It returns true once the collector confirmed.
func (this *collectorGroup) release(replica string, ids []string) bool {
	list := &l8tpollaris.L8PTargetList{}
	for _, id := range ids {
		list.List = append(list.List, &l8tpollaris.L8PTarget{TargetId: id})
	}
	_, err := this.requestList(this.live[replica], ifs.DELETE, list)
	if err != nil {
		this.vnic.Resources().Logger().Error("Targets sync: replica ", replica, " did not release ", len(ids),
			" targets: ", err.Error())
		return false
	}
	return true
}

// replicas returns the live replicas, in a fixed order.
func (this *collectorGroup) replicas() []string {
	result := make([]string, 0, len(this.live))
	for replica := range this.live {
		result = append(result, replica)
	}
	sort.Strings(result)
	return result
}

// assign gives each target without an owner to the live replica with the fewest
// targets, and moves targets from replicas with more than their even share.
func (this *collectorGroup) assign(targets map[string]*l8tpollaris.L8PTarget) {
	live := this.replicas()
	if this.silent || this.joining || len(live) == 0 {
		// A collector that is silent or joining may be running any of the targets
		// without an owner.
		return
	}

	ids := make([]string, 0, len(targets))
	for id := range targets {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	owned := make(map[string][]string) // replica -> its targets
	for _, replica := range live {
		owned[replica] = nil
	}
	unowned := make([]string, 0)
	for _, id := range ids {
		if owner, ok := this.owners[id]; ok {
			owned[owner] = append(owned[owner], id)
		} else {
			unowned = append(unowned, id)
		}
	}
	fewest := func() string {
		result := live[0]
		for _, replica := range live {
			if len(owned[replica]) < len(owned[result]) {
				result = replica
			}
		}
		return result
	}

	for _, id := range unowned {
		replica := fewest()
		this.owners[id] = replica
		owned[replica] = append(owned[replica], id)
	}

	// The replicas that are down count too, because they keep their targets.
	share := (len(ids) + len(owned) - 1) / len(owned)
	for _, from := range live {
		moves := make(map[string]string) // target ID -> new replica
		moved := make([]string, 0)
		for len(owned[from]) > share {
			to := fewest()
			if len(owned[to]) >= share {
				break
			}
			last := len(owned[from]) - 1
			id := owned[from][last]
			owned[from] = owned[from][:last]
			owned[to] = append(owned[to], id)
			moves[id] = to
			moved = append(moved, id)
		}
		// The new collector starts a target only after the old one confirmed that
		// it stopped. Without that, the target stays where it is.
		if len(moved) > 0 && this.release(from, moved) {
			for id, to := range moves {
				this.owners[id] = to
			}
		}
	}
}
