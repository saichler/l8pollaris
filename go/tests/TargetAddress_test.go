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
	"testing"

	"github.com/saichler/l8srlz/go/serialize/object"
	"github.com/saichler/probler/go/prob/common"
	"github.com/saichler/probler/go/prob/common/creates"
)

// A deleted target's address can be registered again, and not before that.
func TestDeletedTargetAddressIsReleased(t *testing.T) {
	nic := topo.VnicByVnetNum(2, 2)
	service := activateTargets(nic)

	target := creates.CreateDevice("10.99.88.1", common.NetworkDevice_Links_ID, "sim")
	target.TargetId = "address-first"
	if resp := service.Post(object.New(nil, target), nic); resp.Error() != nil {
		t.Fatal(resp.Error())
	}

	second := creates.CreateDevice("10.99.88.1", common.NetworkDevice_Links_ID, "sim")
	second.TargetId = "address-second"
	if resp := service.Post(object.New(nil, second), nic); resp.Error() == nil {
		t.Fatal("two targets got the same address")
	}

	query, err := object.NewQuery("select * from L8PTarget where targetId=address-first", nic.Resources())
	if err != nil {
		t.Fatal(err)
	}
	if resp := service.Delete(query, nic); resp.Error() != nil {
		t.Fatal(resp.Error())
	}
	if resp := service.Post(object.New(nil, second), nic); resp.Error() != nil {
		t.Fatal("the deleted target's address is still taken: ", resp.Error())
	}
}
