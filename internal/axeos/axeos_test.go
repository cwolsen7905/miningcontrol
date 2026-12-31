package axeos

import (
	"testing"
)

func TestValidHost(t *testing.T) {
	for h, ok := range map[string]bool{"10.50.6.177": true, "192.168.1.5:80": true, "8.8.8.8": false, "evil.com": false, "169.254.169.254": false, "10.0.0.1/x": false, "": false} {
		if (ValidHost(h) == nil) != ok {
			t.Errorf("validHost(%q) ok != %v", h, ok)
		}
	}
}
