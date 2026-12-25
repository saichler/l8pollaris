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
	"fmt"

	"github.com/saichler/l8pollaris/go/types/l8tpollaris"
	"github.com/saichler/l8srlz/go/serialize/object"
	"github.com/saichler/l8types/go/ifs"
)

// writeBatch is how many targets are written to the database at once.
const writeBatch = 500

// startStopAll starts or stops all the targets of a type. Only the service leader
// does it. It updates the state of the targets in the database, and then:
//   - Up: asks for a sync, which sends each collector its targets. This is done
//     even if no state changed, so it also recovers targets that are already Up.
//   - Down: tells all the collectors to stop each target.
func (this *TargetCallback) startStopAll(state l8tpollaris.L8PTargetState, typ l8tpollaris.L8PTargetType, vnic ifs.IVNic) {
	r := vnic.Resources()
	if r.Services().GetLeader(ServiceName, ServiceArea) != r.SysConfig().LocalUuid {
		return
	}

	opposite := l8tpollaris.L8PTargetState_Down
	switch state {
	case l8tpollaris.L8PTargetState_Up:
	case l8tpollaris.L8PTargetState_Down:
		opposite = l8tpollaris.L8PTargetState_Up
	default:
		r.Logger().Error("Not Supported Target State ", state.String())
		return
	}

	targets, err := this.readTargets(fmt.Sprintf("InventoryType=%d and (State=0 or State=%d)", typ, opposite), vnic)
	if err != nil {
		r.Logger().Error("Targets: cannot read the targets to change to ", state.String(), ": ", err.Error())
		return
	}
	for _, target := range targets {
		target.State = state
	}
	for start := 0; start < len(targets); start += writeBatch {
		// No built-in min: users of this module compile it as Go 1.16.
		end := start + writeBatch
		if end > len(targets) {
			end = len(targets)
		}
		batch := targets[start:end]
		if err = this.iorm.Write(ifs.PATCH, object.New(nil, batch), r); err != nil {
			r.Logger().Error(err.Error())
		}
	}

	if state == l8tpollaris.L8PTargetState_Up {
		this.sync.request()
		return
	}
	for _, target := range targets {
		if err = this.sync.stop(target); err != nil {
			r.Logger().Error("Targets: cannot stop ", target.TargetId, ": ", err.Error())
		}
	}
}
