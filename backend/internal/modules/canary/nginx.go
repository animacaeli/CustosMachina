package canary

import (
	"crypto/rand"
	"fmt"
	"regexp"
	"strings"

	"github.com/custos-machina/backend/internal/pkg/routeprobe"
)

// 空值仅用于未记录过入口的单域存量项目。
type backendsConf struct {
	prodBackend   string
	canaryBackend string
}

func renderNginx(proj string, policies []Policy, activeColor string, backends backendsConf) (string, error) {
	c, err := renderConfig(proj, policies, activeColor, backends)
	return c.Content, err
}

var headerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*$`)

func validHeader(key string) bool {
	return headerName.MatchString(key) && !strings.EqualFold(key, "X-Custos-Probe") && !strings.EqualFold(key, "Host")
}

// 同一份配置用于业务 server 的 proxy_pass 与 18999 诊断入口。
// 核对依据为实际业务请求的 upstream_addr，不能用诊断入口替代业务入口。
func renderConfig(proj string, policies []Policy, activeColor string, backends backendsConf) (routeprobe.Config, error) {
	c := routeprobe.Config{Project: proj, Key: rand.Text(), Generation: rand.Text()}
	c.Prod = strings.TrimSuffix(backends.prodBackend, ":80")
	if c.Prod == "" {
		c.Prod = proj + "-prod-server-1"
		if activeColor != "" {
			c.Prod = proj + "-prod-" + activeColor + "-server-1"
		}
	}
	var headers []Policy
	for _, p := range policies {
		switch p.Type {
		case TypeHeader:
			if !validHeader(p.HeaderKey) || strings.ContainsAny(p.HeaderValue, "\r\n") {
				return c, fmt.Errorf("无效或保留的灰度请求头 %q", p.HeaderKey)
			}
			if c.Header != "" && !strings.EqualFold(c.Header, p.HeaderKey) {
				return c, fmt.Errorf("同一项目的请求头策略须使用相同的键")
			}
			c.Header, c.Value = p.HeaderKey, p.HeaderValue
			headers = append(headers, p)
		case TypeTraffic:
			c.Percent += p.TrafficPercent
		}
	}
	if c.Percent < 0 || c.Percent > 100 {
		return c, fmt.Errorf("灰度流量比例超出范围")
	}
	if len(headers) > 0 || c.Percent > 0 {
		c.Canary = strings.TrimSuffix(backends.canaryBackend, ":80")
		if c.Canary == "" {
			c.Canary = proj + "-canary-server-1"
		}
	}

	var b strings.Builder
	// nginx 变量名只支持字母、数字和下划线。转义后相近的项目名不会共用变量。
	v := strings.NewReplacer("_", "_5f", "-", "_2d", ".", "_2e").Replace(proj)
	fmt.Fprintf(&b, "# CustosMachina %s, proxy_pass http://$%s_route, add_header X-Custos-Route $%s_receipt always\n", proj, v, v)
	fmt.Fprintf(&b, "upstream %s-prod-upstream { server %s:80; }\n", proj, c.Prod)
	if c.Canary != "" {
		fmt.Fprintf(&b, "upstream %s-canary-upstream { server %s:80; }\n", proj, c.Canary)
	}

	if len(headers) > 0 {
		key := strings.ToLower(strings.ReplaceAll(c.Header, "-", "_"))
		fmt.Fprintf(&b, "map $http_%s $%s_canary_hit {\n\tdefault 0;\n", key, v)
		for _, p := range headers {
			fmt.Fprintf(&b, "\t%q 1;\n", p.HeaderValue)
		}
		b.WriteString("}\n")
	} else {
		fmt.Fprintf(&b, "map $host $%s_canary_hit { default 0; }\n", v)
	}
	// 正常流量仍按原来的客户端地址与 UA 分桶。仅本轮随机探测键固定抽样，
	// 两个输入在 nginx split_clients 的哈希分布中分别位于 99.58% 和 0.68%。
	if c.Percent > 0 && c.Percent < 100 {
		fmt.Fprintf(&b, "map $http_x_custos_probe $%s_split_key {\n", v)
		fmt.Fprintf(&b, "\tdefault \"${remote_addr}${http_user_agent}\";\n\t%s custos308;\n\t%s-split custos161;\n}\n", c.Key, c.Key)
		fmt.Fprintf(&b, "split_clients \"$%s_split_key\" $%s_traffic_split {\n\t%d.00%% canary;\n\t* stable;\n}\n", v, v, c.Percent)
	} else if c.Percent == 100 {
		// 全量灰度时另发一次仅供探测的正式请求，确认正式入口仍可供回切。
		fmt.Fprintf(&b, "map $http_x_custos_probe $%s_traffic_split { default canary; %s stable; }\n", v, c.Key)
	} else {
		fmt.Fprintf(&b, "map $host $%s_traffic_split { default stable; }\n", v)
	}
	fmt.Fprintf(&b, "map \"$%s_canary_hit:$%s_traffic_split\" $%s_route {\n", v, v, v)
	if c.Canary != "" {
		fmt.Fprintf(&b, "\tdefault %s-canary-upstream;\n\t0:stable %s-prod-upstream;\n", proj, proj)
	} else {
		fmt.Fprintf(&b, "\tdefault %s-prod-upstream;\n", proj)
	}
	b.WriteString("}\n")
	fmt.Fprintf(&b, "map $http_x_custos_probe $%s_receipt {\n\tdefault \"\";\n", v)
	fmt.Fprintf(&b, "\t%s \"%s $upstream_addr\";\n\t%s-split \"%s $upstream_addr\";\n}\n", c.Key, c.Generation, c.Key, c.Generation)
	fmt.Fprintf(&b, `server {
	listen 18999;
	server_name canary-test.%s.local;
	location = /_canary_check { return 200 "backend=$%s_route\n"; }
	location / {
		proxy_pass http://$%s_route;
		proxy_set_header X-Custos-Probe "";
		add_header X-Backend $%s_route always;
	}
}
`, proj, v, v, v)
	c.Content = b.String()
	return c, nil
}
