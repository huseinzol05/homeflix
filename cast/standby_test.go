package cast

import "testing"

func TestStandby(t *testing.T) {
	c := &Client{}
	c.onReceiverStatus([]byte(`{"status":{"isStandBy":true,"volume":{"level":0.5}}}`))
	if !c.Status().Standby {
		t.Error("the TV is off")
	}
	c.onReceiverStatus([]byte(`{"status":{"isStandBy":false,"volume":{"level":0.5}}}`))
	if c.Status().Standby {
		t.Error("the TV is on")
	}
}
