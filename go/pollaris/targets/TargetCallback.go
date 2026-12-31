// © 2025 Sharon Aicler (saichler@gmail.com)
//
// Layer 8 Ecosystem is licensed under the Apache License, Version 2.0.
// You may obtain a copy of the License at:
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package targets

import (
	"errors"
	"fmt"
	"github.com/saichler/l8orm/go/orm/common"
	"github.com/saichler/l8pollaris/go/types/l8tpollaris"
	"github.com/saichler/l8types/go/ifs"
	"sync"
)

// TargetCallback implements lifecycle hooks for target operations.
// It provides Before and After callbacks that are invoked during
// target CRUD operations to perform validation, address tracking,
// and collector notification.
type TargetCallback struct {
	// addressValidation tracks all registered IP addresses to prevent duplicates
	addressValidation *sync.Map
	// iorm is the ORM interface for database operations
	iorm common.IORM
	// sync sends the collectors the targets they should poll
	sync *targetSync
}

// newTargetCallback creates a new TargetCallback with the given ORM interface.
// It initializes the address validation map for tracking registered IPs.
func newTargetCallback(iorm common.IORM, vnic ifs.IVNic) *TargetCallback {
	callback := &TargetCallback{addressValidation: &sync.Map{}, iorm: iorm}
	callback.sync = newTargetSync(callback, vnic)
	return callback
}

// Before is called before a target operation is persisted.
// For POST operations:
//   - Handles TargetAction requests to start/stop all targets of a type
//   - Validates IP addresses for L8PTargetList and L8PTarget to prevent duplicates
//
// For PATCH operations:
//   - Verifies the target exists before allowing updates
//
// Returns (elements, continue, error) where:
//   - elements: modified element(s) to process
//   - continue: whether to proceed with the operation
//   - error: any validation error
func (this *TargetCallback) Before(elem interface{}, action ifs.Action, notification bool, vnic ifs.IVNic) (interface{}, bool, error) {
	switch action {
	case ifs.POST:
		if !notification {
			targetAction, ok := elem.(*l8tpollaris.TargetAction)
			if ok {
				fmt.Println("Performing Action:", targetAction)
				this.startStopAll(targetAction.ActionState, targetAction.ActionType, vnic)
				return nil, false, nil
			}
			list, ok := elem.(*l8tpollaris.L8PTargetList)
			if ok {
				elems := make([]interface{}, 0)
				for _, item := range list.List {
					err := this.validateNewIP(item)
					if err != nil {
						return nil, true, err
					}
					elems = append(elems, item)
				}
				return elems, true, nil
			}
			item, ok := elem.(*l8tpollaris.L8PTarget)
			if ok {
				err := this.validateNewIP(item)
				if err != nil {
					return nil, true, err
				}
			}
		}
	case ifs.PATCH:
		if !notification {
			target, ok := elem.(*l8tpollaris.L8PTarget)
			if !ok {
				return nil, true, errors.New("invalid target")
			}
			_, err := Target(target.TargetId, vnic)
			if err != nil {
				return nil, true, err
			}
		}
	}

	return nil, true, nil
}

// After is called after a target operation is persisted. A target that is now Up
// is started by the next sync, which is requested here. A target that was changed
// to Down is stopped right away. A deleted target's addresses are free again.
//
// Returns (nil, true, error) - the first return value is unused for After callbacks.
func (this *TargetCallback) After(elem interface{}, action ifs.Action, notification bool, vnic ifs.IVNic) (interface{}, bool, error) {
	if action == ifs.DELETE && !notification {
		target, ok := elem.(*l8tpollaris.L8PTarget)
		if !ok {
			return nil, true, errors.New("invalid target")
		}
		this.releaseIPs(target)
		return nil, true, nil
	}
	if notification || (action != ifs.POST && action != ifs.PUT && action != ifs.PATCH) {
		return nil, true, nil
	}
	target, ok := elem.(*l8tpollaris.L8PTarget)
	if !ok {
		return nil, true, errors.New("invalid target")
	}
	switch target.State {
	case l8tpollaris.L8PTargetState_Up:
		this.sync.request()
	case l8tpollaris.L8PTargetState_Down:
		if action == ifs.POST {
			break // a new target, which nothing polls
		}
		// The patch may have only the ID and the state.
		currTarget, err := Target(target.TargetId, vnic)
		if err != nil {
			return nil, true, err
		}
		vnic.Resources().Logger().Info("Sending stop target to the collectors, with hosts ", currTarget.Hosts)
		return nil, true, this.sync.stop(currTarget)
	}
	return nil, true, nil
}

// validateNewIP validates that all IP addresses in the target are unique.
// It checks each host's protocol configurations for duplicate addresses.
// If validation passes, the addresses are registered in the addressValidation map.
// Returns an error if the target has no hosts, hosts have no configs, or
// any address is already registered.
func (this *TargetCallback) validateNewIP(target *l8tpollaris.L8PTarget) error {
	if target.Hosts == nil || len(target.Hosts) == 0 {
		return errors.New("invalid target, has no hosts")
	}
	for _, host := range target.Hosts {
		if host.Configs == nil || len(host.Configs) == 0 {
			return errors.New("invalid target, host has no configs")
		}
		for _, p := range host.Configs {
			_, ok := this.addressValidation.Load(p.Addr)
			if ok {
				return errors.New("invalid target, address " + p.Addr + " already exists")
			}
		}
		for _, p := range host.Configs {
			this.addressValidation.Store(p.Addr, true)
		}
	}
	return nil
}

// releaseIPs frees the addresses that validateNewIP registered for the target.
func (this *TargetCallback) releaseIPs(target *l8tpollaris.L8PTarget) {
	for _, host := range target.Hosts {
		for _, p := range host.Configs {
			this.addressValidation.Delete(p.Addr)
		}
	}
}
