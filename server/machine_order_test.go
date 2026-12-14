package main

import (
	"slices"
	"testing"
)

func TestMachineCmp(t *testing.T) {
	names := []string{"dev", "macs", "alpha", "zeta"}
	slices.SortStableFunc(names, machineCmp([]string{"macs", "dev", "gone"}))
	if want := []string{"macs", "dev", "alpha", "zeta"}; !slices.Equal(names, want) {
		t.Fatalf("排完是 %v，要 %v", names, want)
	}
	slices.SortStableFunc(names, machineCmp(nil))
	if want := []string{"alpha", "dev", "macs", "zeta"}; !slices.Equal(names, want) {
		t.Fatalf("没排过就按名字：%v", names)
	}
}

func TestCleanMachineOrder(t *testing.T) {
	got, err := cleanMachineOrder([]string{"macs", "dev", "macs"})
	if err != nil || !slices.Equal(got, []string{"macs", "dev"}) {
		t.Fatalf("去重：%v %v", got, err)
	}
	if _, err := cleanMachineOrder([]string{"../x"}); err == nil {
		t.Fatal("名字不对要拒")
	}
}
