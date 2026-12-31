package main

import (
	"slices"
	"testing"

	"maze/internal/nodeapi"
)

func TestParseMounts(t *testing.T) {
	info := `1 0 8:3 / / rw - ext4 /dev/sda3 rw
2 1 8:3 /x /pods/a/mount rw,relatime shared:1 - ext4 /dev/sda3 rw
3 2 8:4 / /pods/a/mount/my\040disk rw - ext4 /dev/sdb rw
4 1 8:3 /x /pods/ab/mount rw - ext4 /dev/sda3 rw
`
	if got := parseMounts(info, "/pods/a"); !slices.Equal(got, []string{"/pods/a/mount", "/pods/a/mount/my disk"}) {
		t.Errorf("得到 %q", got)
	}
}

func TestAllowed(t *testing.T) {
	d := &driver{Driver: nodeapi.Driver{Dirs: []string{"/home/u", "/data"}}}
	for _, c := range []struct {
		s  nodeapi.Source
		ok bool
	}{
		{nodeapi.Source{Path: "/home/u/Documents"}, true},
		{nodeapi.Source{Path: "/data/v", Upper: "/data/.maze/u", Work: "/data/.maze/w"}, true},
		{nodeapi.Source{}, false},
		{nodeapi.Source{Path: "/home/u"}, false},
		{nodeapi.Source{Path: "/home/user2/x"}, false},
		{nodeapi.Source{Path: "/home/u/../other"}, false},
		{nodeapi.Source{Path: "/data/v", Upper: "/etc", Work: "/data/w"}, false},
	} {
		if err := d.allowed(c.s); (err == nil) != c.ok {
			t.Errorf("%+v：%v", c.s, err)
		}
	}
}
