package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// 机器的排列顺序：侧栏里一台一组的对话、机器切换菜单、设置 → 机器的列表，都照这一份摆
// （页面那头是 ui/src/views/settings-machines.tsx 每台 ⋯ 里的上移 / 下移）。
// 存在主机 settings.json 的 machineOrder 下，只记名字；名单里没有的（新加的、没排过的）排在后面，按名字。
// 主机自己（不只当网页主机时它也跑对话）照旧排第一个，不归这份名单管（node.go 的 handleMachines）

const maxMachineOrder = 64

// machineCmp 比两台机器的名字：名单里的按名单，名单外的排在后面、互相按名字
func machineCmp(order []string) func(a, b string) int {
	rank := make(map[string]int, len(order))
	for i, n := range order {
		if _, ok := rank[n]; !ok {
			rank[n] = i
		}
	}
	pos := func(n string) int {
		if i, ok := rank[n]; ok {
			return i
		}
		return len(order)
	}
	return func(a, b string) int {
		if c := cmp.Compare(pos(a), pos(b)); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	}
}

func (s *Server) machineCmp() func(a, b string) int {
	return machineCmp(s.settings.get().MachineOrder)
}

// cleanMachineOrder 校验、去重，顺序照页面给的
func cleanMachineOrder(in []string) ([]string, error) {
	if len(in) > maxMachineOrder {
		return nil, fmt.Errorf("最多排 %d 台机器", maxMachineOrder)
	}
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, n := range in {
		if !nodeNameRe.MatchString(n) {
			return nil, errors.New("机器名不对")
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out, nil
}

// handleMachineOrder：POST /api/machines/order {order: [机器名…]} 整份换掉
func (s *Server) handleMachineOrder(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Order *[]string `json:"order"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil || body.Order == nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	order, err := cleanMachineOrder(*body.Order)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.settings.update(func(v *Settings) { v.MachineOrder = order }); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"order": order})
}
