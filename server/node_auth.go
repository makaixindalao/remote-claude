package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 节点怎么向主机证明自己（主机那头的整体设计见 node.go，钥匙存在哪见 node_registry.go）。
//
// 每台节点在主机上登记时拿到一把自己的钥匙（RCWEB_NODE_KEY）。连主机时不发钥匙本身，发拿它算的 HMAC：
//
//	Authorization: Rcweb-Node v=1,name=<节点名>,ts=<unix 秒>,n=<一次性随机数>,mac=HMAC(钥匙, "<做什么>|<节点名>|<ts>|<n>")
//
// 明文 HTTP 上路过的人看得见签名，但拿它没用：时间差 5 分钟以上的不收，同一个随机数主机只收一次，换个用途（下载 / 控制连接）
// 签名也对不上。主机收下控制连接时在应答里也签一句（X-Rcweb-Hub-Proof），节点据此确认对面真是主机 —— 只有主机和
// 这台节点知道这把钥匙，连到假主机上的节点会自己断开。之后的数据连接用这一次连接的会话钥匙签主机给的一次性号。
//
// 挡不住的：有人在路上把已经建好的连接整条接管（没有 TLS 就没有通道绑定）。所以主机能用 https 就用 https（wss）。
//
// 早先的节点（经 SSH 隧道连、共用 node-token，见 node.go）照旧走 Authorization: Bearer，两种都收。

const (
	nodeAuthScheme = "Rcweb-Node"
	nodeAuthSkew   = 5 * time.Minute // 两边的钟差多少还认
	hubProofHeader = "X-Rcweb-Hub-Proof"
)

// nodeMAC：HMAC-SHA256(钥匙, 各段用 | 连起来)，十六进制。钥匙按字符串原样用（安装脚本里是 openssl dgst -hmac "$KEY"）
func nodeMAC(key string, parts ...string) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(m.Sum(nil))
}

func macEqual(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// nodeSig：Authorization 头里那一组
type nodeSig struct {
	Name, TS, N, ID, Mac string
}

// signNode：节点这头签一次。what 是用途：link（控制连接）、download:<系统-架构>（下载新版本）
func signNode(key, name, what string, now time.Time) (header string, sig nodeSig) {
	sig = nodeSig{Name: name, TS: strconv.FormatInt(now.Unix(), 10), N: randHex(16)}
	sig.Mac = nodeMAC(key, what, name, sig.TS, sig.N)
	return fmt.Sprintf("%s v=1,name=%s,ts=%s,n=%s,mac=%s", nodeAuthScheme, name, sig.TS, sig.N, sig.Mac), sig
}

// signConn：数据连接。sess 是这一次控制连接的会话钥匙（linkSessionKey），id 是主机在控制连接上给的一次性号
func signConn(sess, name, id string) string {
	return fmt.Sprintf("%s v=1,name=%s,id=%s,mac=%s", nodeAuthScheme, name, id, nodeMAC(sess, "conn", id))
}

// linkSessionKey：控制连接建好以后，两边各自算出来的会话钥匙（不在线上传）
func linkSessionKey(key string, sig nodeSig) string {
	return nodeMAC(key, "session", sig.Name, sig.TS, sig.N)
}

// hubProof：主机收下控制连接时回的那一句。节点拿同一把钥匙算一遍对得上，才认对面是主机
func hubProof(key string, sig nodeSig) string {
	return nodeMAC(key, "hub", "link", sig.Name, sig.TS, sig.N)
}

// parseNodeAuth：读 Authorization: Rcweb-Node …。不是这种的返回 false
func parseNodeAuth(h string) (nodeSig, bool) {
	rest, ok := strings.CutPrefix(h, nodeAuthScheme+" ")
	if !ok {
		return nodeSig{}, false
	}
	var sig nodeSig
	v := ""
	for _, kv := range strings.Split(rest, ",") {
		k, val, _ := strings.Cut(strings.TrimSpace(kv), "=")
		switch k {
		case "v":
			v = val
		case "name":
			sig.Name = val
		case "ts":
			sig.TS = val
		case "n":
			sig.N = val
		case "id":
			sig.ID = val
		case "mac":
			sig.Mac = val
		}
	}
	return sig, v == "1" && sig.Name != "" && sig.Mac != ""
}

// nonceCache：收过的随机数，在有效期内再来一次就是重放
type nonceCache struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

// fresh：第一次见到就记下、返回 true
func (c *nonceCache) fresh(n string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[string]time.Time{}
	}
	if len(c.seen) > 512 {
		for k, t := range c.seen {
			if now.Sub(t) > 2*nodeAuthSkew {
				delete(c.seen, k)
			}
		}
	}
	if _, dup := c.seen[n]; dup {
		return false
	}
	c.seen[n] = now
	return true
}

var errNodeAuth = errors.New("节点的签名不对")

// verifyNode：主机这头验 Rcweb-Node 签名（控制连接、下载）。返回签名里的那一组和这台节点的钥匙
func (h *nodeHub) verifyNode(r *http.Request, what string) (nodeSig, string, error) {
	sig, ok := parseNodeAuth(r.Header.Get("Authorization"))
	if !ok || sig.N == "" || sig.TS == "" {
		return sig, "", errNodeAuth
	}
	key := h.reg.key(sig.Name)
	if key == "" {
		return sig, "", fmt.Errorf("主机上没有登记 %s 这台机器（在网页上「设置 → 机器」里加，或者它已经被删了）", sig.Name)
	}
	ts, err := strconv.ParseInt(sig.TS, 10, 64)
	now := time.Now()
	if err != nil || now.Sub(time.Unix(ts, 0)).Abs() > nodeAuthSkew {
		return sig, "", fmt.Errorf("两边的时间差太多（节点 %s，主机 %s）：对一下钟", sig.TS, strconv.FormatInt(now.Unix(), 10))
	}
	if !macEqual(sig.Mac, nodeMAC(key, what, sig.Name, sig.TS, sig.N)) {
		return sig, "", errors.New("钥匙不对（RCWEB_NODE_KEY 要和主机上给这台的那把一样；重新生成过的话要用新的）")
	}
	if !h.nonces.fresh(sig.N, now) {
		return sig, "", errors.New("这个签名用过了")
	}
	return sig, key, nil
}
