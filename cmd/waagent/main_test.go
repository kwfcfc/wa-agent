// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package main

import (
	"reflect"
	"testing"
)

func TestSplitCommand(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"dsh --profile acp", []string{"dsh", "--profile", "acp"}},
		{"  dsh   acp  ", []string{"dsh", "acp"}},
		{
			`dsh --patch '/a dir/x.yml'`,
			[]string{"dsh", "--patch", "/a dir/x.yml"},
		},
		{
			`dsh --patch "/a dir/x.yml"`,
			[]string{"dsh", "--patch", "/a dir/x.yml"},
		},
		{
			`dsh --patch /a\ dir/x.yml`,
			[]string{"dsh", "--patch", "/a dir/x.yml"},
		},
		{`run --x=''`, []string{"run", "--x="}},
		{`run '' b`, []string{"run", "", "b"}},
		{`say 'it"s' "a\"b"`, []string{"say", `it"s`, `a"b`}},
	} {
		got, err := splitCommand(tc.in)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf(
				"splitCommand(%q) = %q, %v; want %q",
				tc.in,
				got,
				err,
				tc.want,
			)
		}
	}
	for _, bad := range []string{
		"", "   ", `dsh 'open`, `dsh "open`, `dsh trailing\`,
	} {
		if got, err := splitCommand(bad); err == nil {
			t.Errorf("splitCommand(%q) = %q; want an error", bad, got)
		}
	}
}
