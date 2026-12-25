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

// Package targets provides target lifecycle management for the Layer 8 ecosystem.
// It handles the creation, persistence, and distribution of polling targets
// to collectors, using PostgreSQL for storage. TargetSync.go decides which
// collector polls each target and keeps it polled.
package targets

import (
	"time"

	"github.com/saichler/l8pollaris/go/types/l8tpollaris"
	"github.com/saichler/l8ql/go/gsql/interpreter"
	"github.com/saichler/l8types/go/ifs"
)

// InitTargets runs as a goroutine, as long as the service does. After a delay
// that lets the system stabilize, it registers the addresses of the targets that
// are in the database, so they are not added twice, and starts the sync that
// keeps the Up targets polled.
func (this *TargetCallback) InitTargets(vnic ifs.IVNic) {
	time.Sleep(SyncStartDelay)
	targets, err := this.readTargets("", vnic)
	if err != nil {
		vnic.Resources().Logger().Error("Targets: cannot read the addresses of the targets: ", err.Error())
	}
	for _, target := range targets {
		this.validateNewIP(target)
	}
	this.sync.run()
}

// readTargets reads all the targets that match the criteria, or all the targets
// if it is empty. It is one query without pages, so a target that changes during
// the read cannot move another one out of it.
func (this *TargetCallback) readTargets(criteria string, vnic ifs.IVNic) ([]*l8tpollaris.L8PTarget, error) {
	gsql := "select * from L8PTarget"
	if criteria != "" {
		gsql += " where " + criteria
	}
	q, err := interpreter.NewQuery(gsql, vnic.Resources())
	if err != nil {
		return nil, err
	}
	resp := this.iorm.Read(q, vnic.Resources())
	if resp.Error() != nil {
		return nil, resp.Error()
	}
	result := make([]*l8tpollaris.L8PTarget, 0, len(resp.Elements()))
	for _, elem := range resp.Elements() {
		if target, ok := elem.(*l8tpollaris.L8PTarget); ok && target != nil {
			result = append(result, target)
		}
	}
	return result, nil
}
