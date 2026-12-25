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
	"sync"
	"time"

	"github.com/saichler/l8pollaris/go/types/l8tpollaris"
	"github.com/saichler/l8types/go/ifs"
)

var (
	// SyncStartDelay is how long the service waits after it is activated, so the
	// collectors have time to connect.
	SyncStartDelay = time.Second * 30
	// SyncInterval is how often each collector gets the list of all its targets.
	SyncInterval = time.Minute * 3
	// SyncDebounce is how long a requested sync waits for more requests, so many
	// target starts become one message per collector.
	SyncDebounce = time.Second * 5
)

// targetSync keeps the collectors polling the targets that are Up. It sends each
// collector one message with all its Up targets, again and again. The collector
// starts only the targets it is not running, so a collector that crashed gets
// its targets back, and the others do nothing.
//
// Only the goroutine of run uses groups. The other methods may be called from
// any goroutine.
type targetSync struct {
	callback *TargetCallback
	vnic     ifs.IVNic
	requests chan struct{}
	groups   map[collectorService]*collectorGroup
	mtx      sync.Mutex
	stopped  map[string]bool // targets that were stopped since the last read
}

func newTargetSync(callback *TargetCallback, vnic ifs.IVNic) *targetSync {
	return &targetSync{callback: callback, vnic: vnic, requests: make(chan struct{}, 1),
		groups: make(map[collectorService]*collectorGroup), stopped: make(map[string]bool)}
}

// request asks for a sync soon. It never blocks.
func (this *targetSync) request() {
	select {
	case this.requests <- struct{}{}:
	default: // one is already waiting, and it will read the latest state
	}
}

// run syncs now, periodically and on request, as long as the node is running.
func (this *targetSync) run() {
	ticker := time.NewTicker(SyncInterval)
	defer ticker.Stop()
	for this.vnic.Running() {
		this.sync()
		select {
		case <-ticker.C:
		case <-this.requests:
			time.Sleep(SyncDebounce)
			select {
			case <-this.requests:
			default:
			}
		}
	}
}

// sync reads the Up targets and sends each collector its list.
func (this *targetSync) sync() {
	r := this.vnic.Resources()
	if r.Services().GetLeader(ServiceName, ServiceArea) != r.SysConfig().LocalUuid {
		// What another leader assigns is not known here. If this node becomes the
		// leader, it asks the collectors what they are running.
		this.groups = make(map[collectorService]*collectorGroup)
		return
	}

	this.mtx.Lock()
	this.stopped = make(map[string]bool)
	this.mtx.Unlock()

	up, err := this.callback.readTargets(fmt.Sprintf("State=%d", l8tpollaris.L8PTargetState_Up), this.vnic)
	if err != nil {
		r.Logger().Error("Targets sync: cannot read the targets, nothing is sent: ", err.Error())
		return
	}
	for service, targets := range groupTargets(up) {
		if service.name == "" {
			r.Logger().Error("Targets sync: ", len(targets), " targets have a links ID without a collector")
			continue
		}
		group, ok := this.groups[service]
		if !ok {
			group = newCollectorGroup(service, this.vnic)
			this.groups[service] = group
		}
		group.findCollectors()
		if group.joining {
			this.request()
		}
		group.assign(targets)
		this.send(group, targets)
	}
}

// send sends each live collector one message with all its targets.
func (this *targetSync) send(group *collectorGroup, targets map[string]*l8tpollaris.L8PTarget) {
	logger := this.vnic.Resources().Logger()
	waiting := 0
	lists := make(map[string]*l8tpollaris.L8PTargetList)
	// A target that was stopped after the read must not start again: a stop either
	// is seen here, or is sent after these lists.
	this.mtx.Lock()
	defer this.mtx.Unlock()
	for id, target := range targets {
		uuid, live := group.live[group.owners[id]]
		if this.stopped[id] {
			continue
		}
		if !live {
			waiting++
			continue
		}
		if lists[uuid] == nil {
			lists[uuid] = &l8tpollaris.L8PTargetList{}
		}
		lists[uuid].List = append(lists[uuid].List, target)
	}
	if waiting > 0 {
		logger.Warning("Targets sync: ", waiting, " targets wait for a collector of ", group.service.name,
			" area ", group.service.area)
	}
	for uuid, list := range lists {
		err := this.vnic.Unicast(uuid, group.service.name, group.service.area, ifs.POST, list)
		if err != nil {
			logger.Error("Targets sync: cannot send ", len(list.List), " targets to ", uuid, ": ", err.Error())
		}
	}
}

// stop tells all the collectors to stop polling a target, which is Down.
func (this *targetSync) stop(target *l8tpollaris.L8PTarget) error {
	name, area := Links.Collector(target.LinksId)
	this.mtx.Lock()
	defer this.mtx.Unlock()
	this.stopped[target.TargetId] = true
	return this.vnic.Multicast(name, area, ifs.POST, target)
}

// groupTargets groups the targets, by ID, by the collector service that polls them.
func groupTargets(targets []*l8tpollaris.L8PTarget) map[collectorService]map[string]*l8tpollaris.L8PTarget {
	result := make(map[collectorService]map[string]*l8tpollaris.L8PTarget)
	for _, target := range targets {
		service := collectorService{}
		service.name, service.area = Links.Collector(target.LinksId)
		if result[service] == nil {
			result[service] = make(map[string]*l8tpollaris.L8PTarget)
		}
		result[service][target.TargetId] = target
	}
	return result
}
