package canary

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/custos-machina/backend/internal/modules/projects"
	"github.com/custos-machina/backend/internal/pkg/projlock"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// realReader 测试用：直接用同库的 projects.Service 作只读投影
// （测试库建了 projects 同构表，真实实现比 fake 覆盖更全）。
func realReader(db *gorm.DB) projects.Reader {
	return projects.NewService(db, nil)
}

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开内存库失败: %v", err)
	}
	if err := db.AutoMigrate(&projlock.Pending{}, &Policy{}, &Published{}, &projectTbl{}, &buildTbl{}); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	if err := db.Exec("CREATE TABLE blue_green_states (project_id integer primary key, active_container text, promoted_container text)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE TABLE canary_states (project_id integer primary key, container text)").Error; err != nil {
		t.Fatal(err)
	}
	db.Create(&projectTbl{ID: 1, TrafficCap: 50, Name: "Demo"})
	db.Create(&buildTbl{ProjectID: 1, EnvType: "canary", Tag: "canary-20260923-gh", Status: "success"})
	return db
}

type projectTbl struct {
	ID                  uint `gorm:"primarykey"`
	Name                string
	RepoPath            string
	Provider            string
	CIJob               string
	ComposePath         string
	DefaultBranch       string
	TestSlotCount       int
	TestSlotPeak        int
	SlotGraceDays       int
	TrafficCap          int
	NotifyOnSuccess     bool
	NotifyProdGroupID   *uint
	NotifyCanaryGroupID *uint
	NotifyTestGroupID   *uint
}

func (projectTbl) TableName() string { return "projects" }

type buildTbl struct {
	ID        uint `gorm:"primarykey"`
	ProjectID uint
	EnvType   string
	Tag       string
	Status    string
}

func (buildTbl) TableName() string { return "builds" }

// fakeSSH 记录写入内容的假承载层。
type fakeSSH struct {
	lastPath, lastContent string
	calls                 int
	probeErr              error
	lastScript            string
}

func (f *fakeSSH) DeployNginxConf(_ context.Context, _ uint, projName, content string) (string, error) {
	f.calls++
	f.lastPath, f.lastContent = projName, content
	return "ok", nil
}

func (f *fakeSSH) RunCommandOn(_ context.Context, _ uint, _ string, stdin string, _ time.Duration) (string, error) {
	if stdin == "" {
		return "https://demo.example.test/ready", nil
	}
	f.lastScript = stdin
	_, gen, _ := strings.Cut(stdin, "GEN='")
	gen, _, _ = strings.Cut(gen, "'")
	return "custos-route-verified " + gen, f.probeErr
}

func mkInput(typ string, pct int) SavePolicyInput {
	in := SavePolicyInput{Type: typ, BoundTag: "canary-20260923-gh"}
	if typ == TypeHeader {
		in.HeaderKey, in.HeaderValue = "x-canary", "gh"
	} else {
		in.TrafficPercent = pct
	}
	return in
}

func TestTrafficCapValidation(t *testing.T) {
	db := testDB(t)
	svc := NewService(db, &fakeSSH{}, nil, realReader(db))

	if _, err := svc.Create(t.Context(), 1, mkInput(TypeTraffic, 60)); err == nil {
		t.Fatal("单条 60% 应超 50% 上限被拒")
	}
	if _, err := svc.Create(t.Context(), 1, mkInput(TypeTraffic, 30)); err != nil {
		t.Fatalf("30%% 应通过: %v", err)
	}
	// 第二条 30% 会到 60%，拒绝
	if _, err := svc.Create(t.Context(), 1, mkInput(TypeTraffic, 30)); err == nil {
		t.Fatal("总和 60% 应被拒")
	}
	// header 策略不受流量上限约束
	if _, err := svc.Create(t.Context(), 1, mkInput(TypeHeader, 0)); err != nil {
		t.Fatalf("header 策略应通过: %v", err)
	}
	// 绑定不存在的标签
	bad := mkInput(TypeHeader, 0)
	bad.BoundTag = "canary-19990101-xx"
	if _, err := svc.Create(t.Context(), 1, bad); err == nil {
		t.Fatal("未过 CI 的标签应被拒")
	}
}

func TestPublishVersioning(t *testing.T) {
	db := testDB(t)
	ssh := &fakeSSH{}
	svc := NewService(db, ssh, nil, realReader(db))
	// 灰度部署目标
	db.Exec("CREATE TABLE project_env_targets (id integer primary key, project_id integer, env_type text, server_id integer, runtime text)")
	db.Exec("INSERT INTO project_env_targets (project_id, env_type, server_id, runtime) VALUES (1,'canary',7,'compose')")

	h, _ := svc.Create(t.Context(), 1, mkInput(TypeHeader, 0))
	tr, _ := svc.Create(t.Context(), 1, mkInput(TypeTraffic, 20))

	v, _, err := svc.Publish(t.Context(), 1, "u")
	if err != nil || v != 1 || ssh.calls != 1 {
		t.Fatalf("发布异常: v=%d calls=%d err=%v", v, ssh.calls, err)
	}
	if !strings.Contains(ssh.lastContent, "map $http_x_canary") || !strings.Contains(ssh.lastContent, "split_clients") {
		t.Fatalf("渲染缺分流配置:\n%s", ssh.lastContent)
	}
	if !strings.Contains(ssh.lastPath, "demo") {
		t.Fatalf("项目名异常: %s", ssh.lastPath)
	}
	// 两条策略都应是已发布 v1
	var ps []Policy
	db.Where("project_id = 1").Find(&ps)
	for _, p := range ps {
		if p.PublishedVersion != 1 {
			t.Fatalf("策略 %d 版本 = %d, want 1", p.ID, p.PublishedVersion)
		}
	}
	// 修改任一策略 → 回到未发布
	svc.Update(t.Context(), 1, h.ID, mkInput(TypeHeader, 0))
	var hp Policy
	db.First(&hp, h.ID)
	if hp.PublishedVersion != 0 {
		t.Fatal("修改后应回到未发布")
	}
	// 再发布 → v2，且 traffic 策略保持 v1（未变更，但聚合语义是整体替换：全部启用策略升 v2）
	v2, _, _ := svc.Publish(t.Context(), 1, "u")
	if v2 != 2 {
		t.Fatalf("第二次发布版本 = %d, want 2", v2)
	}
	db.First(&hp, h.ID)
	var tp Policy
	db.First(&tp, tr.ID)
	if hp.PublishedVersion != 2 || tp.PublishedVersion != 2 {
		t.Fatalf("聚合发布应整体替换: h=%d t=%d", hp.PublishedVersion, tp.PublishedVersion)
	}
}

func TestRenderNginxMultiTrafficSum(t *testing.T) {
	// 部署模型只有一个 canary 实例：多条 traffic 按总和切灰度
	conf, err := renderNginx("demo", []Policy{
		{Type: TypeTraffic, TrafficPercent: 10},
		{Type: TypeTraffic, TrafficPercent: 20},
	}, "", backendsConf{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conf, "30.00% canary;") {
		t.Fatalf("流量总和渲染异常:\n%s", conf)
	}
}

// binding tag 回归（约定）。
func TestSavePolicyInputBinding(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, body := range []string{
		`{"type":"header","headerKey":"x-canary","headerValue":"gh","boundTag":"canary-20260923-gh"}`,
		`{"type":"traffic","trafficPercent":20,"boundTag":"canary-20260923-gh"}`,
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		var in SavePolicyInput
		if err := c.ShouldBindJSON(&in); err != nil {
			t.Fatalf("绑定失败 body=%s: %v", body, err)
		}
	}
}

// 蓝绿渲染：prod upstream 指向活跃颜色域；无策略也允许（纯蓝绿项目）。
func TestRenderNginxBlueGreen(t *testing.T) {
	conf, err := renderNginx("demo", nil, "green", backendsConf{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conf, "server demo-prod-green-server-1:80;") {
		t.Fatalf("prod upstream 应指向活跃色 green:\n%s", conf)
	}
	if strings.Contains(conf, "demo-prod-blue") {
		t.Fatalf("非活跃色域名不能出现在 conf（nginx -t 会因解析失败报错）:\n%s", conf)
	}
	if strings.Contains(conf, "demo-canary-upstream") {
		t.Fatalf("无策略时不应渲染 canary upstream:\n%s", conf)
	}
	// 有策略时 prod 引用活跃色、canary upstream 正常渲染
	conf2, err := renderNginx("demo", []Policy{{Type: TypeHeader, HeaderKey: "x-canary", HeaderValue: "gh", BoundTag: "t"}}, "blue", backendsConf{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conf2, "server demo-prod-blue-server-1:80;") || !strings.Contains(conf2, "demo-canary-upstream") {
		t.Fatalf("蓝绿+灰度并存渲染异常:\n%s", conf2)
	}
}

func TestPublish_DraftEditAndDeletion_KeepLastConfirmedRules(t *testing.T) {
	// Arrange
	db := testDB(t)
	ssh := &fakeSSH{}
	svc := NewService(db, ssh, nil, realReader(db))
	ctx := t.Context()
	if err := db.Exec("CREATE TABLE project_env_targets (id integer primary key, project_id integer, env_type text, server_id integer)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO project_env_targets (project_id,env_type,server_id) VALUES (1,'canary',7)").Error; err != nil {
		t.Fatal(err)
	}
	in := mkInput(TypeHeader, 0)
	p, err := svc.Create(ctx, 1, in)
	if err != nil {
		t.Fatal(err)
	}
	if v, _, err := svc.Publish(ctx, 1, "admin"); err != nil || v != 1 {
		t.Fatal(v, err)
	}
	// Act
	in.HeaderValue = "future"
	off := false
	in.Enabled = &off
	if _, err := svc.Update(ctx, 1, p.ID, in); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		s := NewService(db, ssh, nil, realReader(db))
		conf, err := s.FullConf(ctx, 1, "blue")
		if err != nil || !strings.Contains(conf, `"gh" 1`) || strings.Contains(conf, "future") {
			t.Fatalf("应用发版改变了生效策略: %v %s", err, conf)
		}
		if _, v, err := s.List(ctx, 1); err != nil || v.Version != 1 {
			t.Fatal(v, err)
		}
	}
	check()
	if err := svc.Delete(ctx, 1, p.ID); err != nil {
		t.Fatal(err)
	}
	check()
	// Assert
	if v, _, err := svc.Publish(ctx, 1, "admin"); err != nil || v != 2 {
		t.Fatal(v, err)
	}
	conf, err := svc.FullConf(ctx, 1, "")
	if err != nil || strings.Contains(conf, "canary-upstream") {
		t.Fatal(conf, err)
	}
	if _, err := svc.Create(ctx, 1, mkInput(TypeTraffic, 10)); err != nil {
		t.Fatal(err)
	}
	ssh.probeErr = context.DeadlineExceeded
	if _, _, err := svc.Publish(ctx, 1, "admin"); err == nil || projlock.Check(db, 1) == nil {
		t.Fatal("探测失败却解除保护")
	}
	if _, v, err := svc.List(ctx, 1); err != nil || v.Version != 2 {
		t.Fatal(v, err)
	}
	if !strings.Contains(ssh.lastScript, "-split") {
		t.Fatal("未验证比例分流")
	}
	conf, err = svc.FullConf(ctx, 1, "green")
	if err != nil || strings.Contains(conf, "canary-upstream") {
		t.Fatal(conf, err)
	}
}

func TestMigratePublished_LegacyRows_RejectAmbiguousHistory(t *testing.T) {
	// Arrange
	db := testDB(t)
	svc := NewService(db, &fakeSSH{}, nil, realReader(db))
	if err := db.Create(&Policy{ProjectID: 1, Enabled: true, Type: TypeTraffic, TrafficPercent: 25, PublishedVersion: 7}).Error; err != nil {
		t.Fatal(err)
	}
	p := Policy{ProjectID: 2, Enabled: true, Type: TypeTraffic, TrafficPercent: 30, PublishedVersion: 6}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&p).Error; err != nil {
		t.Fatal(err)
	}
	// Act
	if err := MigratePublished(db); err != nil {
		t.Fatal(err)
	}
	// Assert
	conf, err := svc.FullConf(t.Context(), 1, "")
	if err != nil || !strings.Contains(conf, "25.00% canary") {
		t.Fatal(conf, err)
	}
	if _, _, err := svc.List(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.FullConf(t.Context(), 2, ""); err == nil || !strings.Contains(err.Error(), "核对") {
		t.Fatalf("未阻断不确定的历史记录: %v", err)
	}
}
