package core

import "testing"

func TestAdmit(t *testing.T) {
	tests := map[string]struct {
		in   AdmitInput
		want Admission
	}{
		"slot free, nobody waiting": {
			AdmitInput{Slots: 1, Size: 5, Ready: true},
			AdmitStart,
		},
		"slot taken": {
			AdmitInput{Slots: 1, Size: 5, InUse: 1, Ready: true},
			AdmitWait,
		},
		"slot free, others waiting": {
			AdmitInput{Slots: 1, Size: 5, Ready: true, Ahead: 1, Waiting: 1},
			AdmitWait,
		},
		"first in line, slot free": {
			AdmitInput{Slots: 1, Size: 5, Ready: true, InLine: true, Waiting: 2},
			AdmitStart,
		},
		"first in line, slot taken": {
			AdmitInput{Slots: 1, Size: 5, InUse: 1, Ready: true, InLine: true, Waiting: 2},
			AdmitWait,
		},
		"second in line, one slot free": {
			AdmitInput{Slots: 1, Size: 5, Ready: true, InLine: true, Ahead: 1, Waiting: 2},
			AdmitWait,
		},
		"second in line, two slots free": {
			AdmitInput{Slots: 2, Size: 5, Ready: true, InLine: true, Ahead: 1, Waiting: 2},
			AdmitStart,
		},
		"in line, line full": {
			AdmitInput{Slots: 1, Size: 1, InUse: 1, Ready: true, InLine: true, Waiting: 1},
			AdmitWait,
		},
		"line full": {
			AdmitInput{Slots: 1, Size: 2, InUse: 1, Ready: true, Waiting: 2},
			AdmitRefuse,
		},
		"line full, slot free": {
			AdmitInput{Slots: 1, Size: 0, Ready: true},
			AdmitStart,
		},
		"no waiting allowed, slot taken": {
			AdmitInput{Slots: 1, Size: 0, InUse: 1, Ready: true},
			AdmitRefuse,
		},
		"those ahead wait for a retry": {
			AdmitInput{Slots: 1, Size: 5, Ready: true, InLine: true, Ahead: 0, Waiting: 3},
			AdmitStart,
		},
		"not ready, slot free": {
			AdmitInput{Slots: 1, Size: 5},
			AdmitWait,
		},
		"not ready, line full": {
			AdmitInput{Slots: 1, Size: 1, Waiting: 3},
			AdmitWait,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := Admit(tt.in); got != tt.want {
				t.Fatalf("Admit(%+v) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}
