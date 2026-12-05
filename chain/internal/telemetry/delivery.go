package telemetry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// The miner and its role workers publish a private receipt per role and report kind.
type Delivery struct {
	Machine string `json:"machine"`
	State   string `json:"state"`
	At      int64  `json:"at"`
	Counter uint64 `json:"counter"`
}

func DeliveryStatus(dir string) func(Report, error) {
	return func(r Report, err error) {
		if dir == "" {
			return
		}
		state := "acknowledged"
		if err != nil {
			state = "pending"
		}
		doc, _ := json.Marshal(Delivery{r.Machine, state, time.Now().Unix(), r.Counter})
		file, err := os.CreateTemp(dir, ".report-*")
		if err != nil {
			return
		}
		defer os.Remove(file.Name())
		_, err = file.Write(doc)
		closed := file.Close()
		if err == nil && closed == nil {
			_ = os.Rename(file.Name(), filepath.Join(dir, string(r.Role)+"-"+string(r.Kind)+".json"))
		}
	}
}
func ReadDelivery(dir string) map[string]Delivery {
	result := map[string]Delivery{}
	if dir == "" {
		return result
	}
	for _, role := range []Role{Miner, Judge, Node} {
		for _, kind := range []Kind{Inventory, Measurements, Heartbeat, Health} {
			k := string(role) + "-" + string(kind)
			raw, err := os.ReadFile(filepath.Join(dir, k+".json"))
			var d Delivery
			if err == nil && json.Unmarshal(raw, &d) == nil && InstanceID(d.Machine) {
				result[k] = d
			}
		}
	}
	return result
}
