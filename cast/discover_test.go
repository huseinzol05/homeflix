package cast

import "testing"

func TestMatch(t *testing.T) {
	now := []Device{{Name: "TV", Addr: "10.0.0.5:8009", ID: "uuid:a"}, {Name: "TV", Addr: "10.0.0.6:8009", ID: "uuid:b"}, {Name: "Bedroom", Addr: "10.0.0.7:8009", ID: "uuid:c"}}
	for _, c := range []struct {
		d    Device
		want string
	}{
		{Device{Name: "TV", Addr: "10.0.0.9:8009", ID: "uuid:b"}, "10.0.0.6:8009"},       // new address
		{Device{Name: "Old name", Addr: "10.0.0.7:8009", ID: "uuid:c"}, "10.0.0.7:8009"}, // new name
		{Device{Name: "Bedroom", Addr: "10.0.0.9:8009", ID: ""}, "10.0.0.7:8009"},        // saved before there were IDs
		{Device{Name: "TV", Addr: "10.0.0.9:8009", ID: ""}, ""},                          // two have this name
		{Device{Name: "TV", Addr: "10.0.0.5:8009", ID: "uuid:gone"}, ""},                 // another TV got its address
	} {
		if got, ok := c.d.Match(now); got.Addr != c.want || ok != (c.want != "") {
			t.Errorf("%+v: got %+v", c.d, got)
		}
	}
}
