// Package routeprobe 确认业务入口使用本轮 nginx 配置，且请求实际到达目标容器。
// 所有命令都通过原部署目标的 SSH 连接执行，不从平台访问业务网络。
package routeprobe

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/custos-machina/backend/internal/pkg/shellx"
)

type Remote interface {
	DeployNginxConf(ctx context.Context, serverID uint, project, content string) (string, error)
	RunCommandOn(ctx context.Context, serverID uint, cmd, stdin string, timeout time.Duration) (string, error)
}

// Config 与 nginx 片段同一次渲染产生，避免核对时重新读取已变化的策略。
type Config struct {
	Project, Content string
	Key, Generation  string
	Prod, Canary     string
	Header, Value    string
	Percent          int
}

type Switch func(context.Context) (string, error)

var (
	validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	validHost = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*$`)
)

// Prepare 在待核对落库、切流和转正改名之前完成。没有可验证的业务入口时停止。
// 目标机本地文件只存 URL，必须指向本机的实际虚拟主机，不允许 18999 测试入口。
func (c Config) Prepare(ctx context.Context, remote Remote, serverID uint, project string) (Switch, error) {
	if c.Project != project {
		return nil, errors.New("项目名称已变化，请重新核对部署目标")
	}
	if !validName.MatchString(c.Project) || !validName.MatchString(c.Prod) ||
		(c.Canary != "" && !validName.MatchString(c.Canary)) || !validName.MatchString(c.Key) || !validName.MatchString(c.Generation) || c.Content == "" {
		return nil, errors.New("缺少可核对的 nginx 配置或入口容器")
	}
	path := "/opt/custos-machina/canary/" + c.Project + ".probe"
	cmd := "command -v curl >/dev/null && command -v docker >/dev/null && cat " + shellx.Quote(path)
	raw, err := remote.RunCommandOn(ctx, serverID, cmd, "", 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("业务入口探测准备失败，请检查目标机 curl、docker 及 %s: %w", path, err)
	}
	script, err := c.Script(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("请检查主机 %d 的 %s: %w", serverID, path, err)
	}
	return func(ctx context.Context) (string, error) {
		out, err := remote.DeployNginxConf(ctx, serverID, c.Project, c.Content)
		if err != nil {
			return out, err
		}
		receipt, err := remote.RunCommandOn(ctx, serverID, "sh -s", script, 35*time.Second)
		if err != nil {
			return out, fmt.Errorf("实际入口探测失败（主机 %d，项目 %s）: %w", serverID, c.Project, err)
		}
		if strings.TrimSpace(receipt) != "custos-route-verified "+c.Generation {
			return out, errors.New("未收到本轮实际入口探测证明，请核对 nginx 与目标容器")
		}
		return out, nil
	}, nil
}

// Script 生成交给目标机 sh 的探测命令。隔离 Compose 演练也执行原脚本。
func (c Config) Script(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !validHost.MatchString(u.Hostname()) ||
		u.User != nil || u.Fragment != "" || u.RawQuery != "" || strings.HasPrefix(strings.ToLower(u.Hostname()), "canary-test.") {
		return "", errors.New("需要无凭据、无查询参数的 HTTP(S) 业务探测地址")
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || n == 18999 {
		return "", errors.New("业务探测端口无效")
	}
	var b strings.Builder
	q := shellx.Quote
	fmt.Fprintf(&b, "URL=%s\nRESOLVE=%s\nGEN=%s\n", q(u.String()), q(u.Hostname()+":"+port+":127.0.0.1"), q(c.Generation))
	b.WriteString(checkScript)
	check := func(name, key, header string) {
		fmt.Fprintf(&b, "check %s %s %s || exit 1\n", q(name), q(key), q(header))
	}
	check(c.Prod, c.Key, "")
	if c.Header != "" {
		check(c.Canary, c.Key, c.Header+": "+c.Value)
	}
	if c.Percent > 0 {
		check(c.Canary, c.Key+"-split", "")
	}
	b.WriteString("echo custos-route-verified \"$GEN\"\n")
	return b.String(), nil
}

// nginx reload 异步切换 worker。只接受新连接、2xx、唯一的本轮证明头，
// 并核对 nginx 实际连接的 IP:端口与运行中目标容器的网卡。不跟随重定向。
const checkScript = `set -eu
check() {
  name=$1
  key=$2
  header=$3
  set --
  if [ -n "$header" ]; then set -- -H "$header"; fi
  for attempt in 1 2 3 4; do
    if response=$(curl -q -fs --globoff --noproxy '*' --resolve "$RESOLVE" \
      --connect-timeout 1 --max-time 2 -H "X-Custos-Probe: $key" -H 'Cache-Control: no-cache' \
      "$@" -o /dev/null -D - -w '%{http_code}' -- "$URL"); then
      peer=$(printf '%s\n' "$response" | tr -d '\r' | awk -v gen="$GEN" '
        tolower($1) == "x-custos-route:" { count++; if (NF==3 && $2==gen) addr=$3 }
        END { if (count==1 && $1 ~ /^2[0-9][0-9]$/) print addr }')
      if [ -n "$peer" ]; then
        ips=$(docker inspect --type container --format '{{if .State.Running}}{{range .NetworkSettings.Networks}}{{println .IPAddress}}{{end}}{{end}}' "$name") || return 1
        for ip in $ips; do
          if [ "$peer" = "$ip:80" ]; then return 0; fi
        done
      fi
    fi
    sleep 0.3
  done
  return 1
}
`
