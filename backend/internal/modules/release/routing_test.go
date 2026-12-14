package release

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/custos-machina/backend/internal/modules/canary"
	"github.com/custos-machina/backend/internal/modules/ci"
	"github.com/custos-machina/backend/internal/modules/projects"
	"github.com/custos-machina/backend/internal/modules/resources"
	"github.com/custos-machina/backend/internal/pkg/crypto"
	"github.com/custos-machina/backend/internal/pkg/projlock"
)

func setupRouting(t *testing.T) (*Service, *fakeDeployer) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/routing.db"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	for _, models := range [][]any{Models(), ci.Models(), projects.Models(), canary.Models()} {
		if err := db.AutoMigrate(models...); err != nil {
			t.Fatal(err)
		}
	}
	d := &fakeDeployer{}
	svc := NewService(db, nil, d, nil, realReader(db), nil, nil)
	ctx := context.Background()
	for _, x := range []any{
		&projects.Project{ID: 1, Name: "demo", RepoPath: "org/demo", Provider: "gitea", ComposePath: "compose.yaml"},
		&projects.EnvTarget{ID: 1, ProjectID: 1, ServerID: 1, EnvType: "prod", Runtime: "compose"},
		&projects.EnvTarget{ID: 2, ProjectID: 1, ServerID: 1, EnvType: "canary", Runtime: "compose"},
		&ci.Build{Source: ci.SourceTag, ProjectID: 1, EnvType: "prod", Tag: "v1", Status: "success"},
		&ci.Build{Source: ci.SourceTag, ProjectID: 1, EnvType: "canary", Tag: "canary-20261214-b", Status: "success"},
	} {
		if err := svc.db.Create(x).Error; err != nil {
			t.Fatal(err)
		}
	}
	git := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("services:\n  server:\n    image: demo\n"))
	}))
	t.Cleanup(git.Close)
	key, err := crypto.NewCipher(strings.Repeat("37", 32))
	if err != nil {
		t.Fatal(err)
	}
	svc.cipher = key
	svc.ci = ci.NewService(svc.db, key, nil, realReader(svc.db))
	if _, err = svc.ci.SaveGlobal(ctx, ci.SaveGlobalInput{GiteaBaseURL: git.URL, GiteaToken: "fixture"}); err != nil {
		t.Fatal(err)
	}
	svc.canary = canary.NewService(svc.db, nil, nil, realReader(svc.db))
	old := drainWindowDefault
	drainWindowDefault = 5 * time.Millisecond
	t.Cleanup(func() { drainWindowDefault = old })
	return svc, d
}

func TestComposeRouting(t *testing.T) {
	ctx := context.Background()
	proj := &projectRow{ID: 1, Name: "demo"}
	input := ReleaseInput{ProjectID: 1, EnvType: "prod", Tag: "v1"}
	original := BGState{ProjectID: 1, ActiveColor: ColorBlue, ActiveContainer: "demo-prod-blue-server-1"}
	t.Run("REL01_FirstRelease", func(t *testing.T) {
		svc, _ := setupRouting(t)
		r, err := runBG(t, svc, proj, input)
		if err != nil || r.Status != ReleaseSuccess {
			t.Fatalf("setup: %v %v", r, err)
		}
		var state BGState
		if err := svc.db.First(&state, 1).Error; err != nil {
			t.Fatal(err)
		}
		if state.ActiveContainer != "demo-prod-blue-server-1" || state.ActiveReleaseID != r.ID {
			t.Errorf("REL01: status=%s color=%s active_container=%q", r.Status, state.ActiveColor, state.ActiveContainer)
		}
	})
	t.Run("promotion", func(t *testing.T) {
		svc, _ := setupRouting(t)
		r, err := runBG(t, svc, proj, input)
		if err != nil || r.Status != ReleaseSuccess {
			t.Fatal(r, err)
		}
		if err := svc.Promote(ctx, 1, "tester"); err != nil {
			t.Fatal(err)
		}
		var state BGState
		if err := svc.db.First(&state, 1).Error; err != nil {
			t.Fatal(err)
		}
		if state.ActiveContainer != "demo-prod-1" || state.PromotedContainer != "demo-prod-1" || state.ActiveReleaseID != r.ID {
			t.Fatalf("incomplete promotion: %+v", state)
		}
		if err := projlock.Check(svc.db, 1); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unconfirmed_legacy_state", func(t *testing.T) {
		for _, container := range []string{"", "demo-prod-green-server-1"} {
			svc, d := setupRouting(t)
			if err := svc.db.Create(&BGState{ProjectID: 1, ActiveColor: ColorBlue, ActiveContainer: container}).Error; err != nil {
				t.Fatal(err)
			}
			r, err := runBG(t, svc, proj, input)
			if err != nil || r.Status != ReleaseFailed || len(d.deployed) > 0 || len(d.destroyed) > 0 {
				t.Fatalf("unexpected changes: %v %v", r, err)
			}
		}
	})
	t.Run("checkpoint_write_failure", func(t *testing.T) {
		svc, d := setupRouting(t)
		if err := svc.db.Exec("CREATE TRIGGER reject_change BEFORE INSERT ON pending_route_changes BEGIN SELECT RAISE(ABORT,'blocked'); END").Error; err != nil {
			t.Fatal(err)
		}
		r, err := runBG(t, svc, proj, input)
		if err != nil || r.Status != ReleaseFailed || len(d.confProjs) > 0 || len(d.destroyed) != 1 {
			t.Fatalf("unexpected switch: %v %v", r, err)
		}
	})
	t.Run("REL02_HealthFailure", func(t *testing.T) {
		svc, d := setupRouting(t)
		st := original
		if err := svc.db.Create(&st).Error; err != nil {
			t.Fatal(err)
		}
		d.waitErr = map[string]error{"demo-prod-green": errors.New("unhealthy")}
		r, err := runBG(t, svc, proj, input)
		if err != nil || r.Status != ReleaseFailed {
			t.Fatalf("setup: %v %v", r, err)
		}
		var state BGState
		if err := svc.db.First(&state, 1).Error; err != nil {
			t.Fatal(err)
		}
		conf, err := svc.canary.FullConf(ctx, 1, state.ActiveColor)
		if err != nil {
			t.Fatal(err)
		}
		if state.ActiveContainer != original.ActiveContainer || strings.Contains(conf, "demo-prod-green") {
			t.Errorf("REL02: color=%s active_container=%q destroyed=%v rendered_green=%t", state.ActiveColor, state.ActiveContainer, d.destroyed, strings.Contains(conf, "demo-prod-green"))
		}
	})
	t.Run("REL03_Concurrent", func(t *testing.T) {
		svc, d := setupRouting(t)
		unlock := projlock.Lock(1)
		for _, tag := range []string{"v1", "v2"} {
			in := input
			in.Tag = tag
			if _, err := svc.startBlueGreen(ctx, proj, &EnvTargetRow{ServerID: 1, Runtime: "compose"}, in, "tester", "services: {}", nil); err != nil {
				unlock()
				t.Fatal(err)
			}
		}
		unlock()
		for i := 0; i < 200; i++ {
			var n int64
			if err := svc.db.Model(&Release{}).Where("status = ?", ReleaseSuccess).Count(&n).Error; err != nil {
				t.Fatal(err)
			}
			if n == 2 {
				release := projlock.Lock(1)
				defer release()
				if len(d.deployed) != 2 || d.deployed[0] != "demo-prod-blue" || d.deployed[1] != "demo-prod-green" ||
					len(d.destroyed) != 1 || d.destroyed[0] != "demo-prod-blue" || svc.ActiveColor(ctx, 1) != ColorGreen {
					t.Errorf("REL03: 2 success, deployed=%v destroyed=%v active=%s", d.deployed, d.destroyed, svc.ActiveColor(ctx, 1))
				}
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("two releases did not finish")
	})
	t.Run("REL04_ReloadTimeout", func(t *testing.T) {
		svc, d := setupRouting(t)
		st := original
		if err := svc.db.Create(&st).Error; err != nil {
			t.Fatal(err)
		}
		d.confErr = context.DeadlineExceeded
		r, err := runBG(t, svc, proj, input)
		if err != nil || len(d.confProjs) == 0 {
			t.Fatalf("setup: %v %v", r, err)
		}
		if len(d.destroyed) > 0 || r.Status != ReleaseFailed {
			t.Errorf("REL04: simulated reload timeout, status=%s destroyed=%v", r.Status, d.destroyed)
		}
		var pending projlock.Pending
		if err := svc.db.First(&pending, 1).Error; err != nil || pending.ReleaseID != r.ID {
			t.Fatalf("pending change missing: %v", err)
		}
		// 新 Service 无进程内待核对状态，仍不得触碰候选。
		reopened, err := gorm.Open(sqlite.Open(svc.db.Dialector.(*sqlite.Dialector).DSN), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := reopened.DB()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		restarted := NewService(reopened, svc.ci, d, nil, realReader(reopened), svc.cipher, svc.canary)
		again, err := runBG(t, restarted, proj, input)
		if err != nil || again.Status != ReleaseFailed || len(d.deployed) != 1 {
			t.Fatalf("second release after timeout: %v, %v", again, err)
		}
		if err := restarted.Promote(ctx, 1, "tester"); err == nil || !strings.Contains(err.Error(), "待核对") {
			t.Fatalf("promotion: %v", err)
		}
		if _, err := restarted.Execute(ctx, ReleaseInput{ProjectID: 1, EnvType: "canary", Tag: "canary-20261214-b"}, "tester"); err == nil || !strings.Contains(err.Error(), "待核对") {
			t.Fatalf("canary after timeout: %v", err)
		}
		if _, _, err := canary.NewService(reopened, nil, nil, realReader(reopened)).Publish(ctx, 1, "tester"); err == nil || !strings.Contains(err.Error(), "待核对") {
			t.Fatalf("policy after timeout: %v", err)
		}
		if err := projlock.Check(svc.db, 2); err != nil {
			t.Fatalf("unrelated project: %v", err)
		}
	})
	t.Run("REL05_CanaryReloadFailure", func(t *testing.T) {
		svc, d := setupRouting(t)
		st := original
		for _, x := range []any{&st, &CanaryState{ProjectID: 1, Domain: "demo-canary-20261213-a", Container: "demo-canary-20261213-a-server-1"}, &canary.Policy{ProjectID: 1, Type: "traffic", TrafficPercent: 10, Enabled: true, PublishedVersion: 1, BoundTag: "canary-20261213-a"}} {
			if err := svc.db.Create(x).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := canary.MigratePublished(svc.db); err != nil {
			t.Fatal(err)
		}
		d.confErr = errors.New("nginx reload failed")
		r, err := svc.Execute(ctx, ReleaseInput{ProjectID: 1, EnvType: "canary", Tag: "canary-20261214-b"}, "tester")
		if err != nil || len(d.confProjs) == 0 {
			t.Fatalf("setup: %v %v", r, err)
		}
		if r.Status == ReleaseSuccess || len(d.destroyed) > 0 {
			t.Errorf("REL05: simulated reload failed, status=%s destroyed=%v", r.Status, d.destroyed)
		}
		var current CanaryState
		if err := svc.db.First(&current, 1).Error; err != nil || current.Domain != "demo-canary-20261213-a" {
			t.Fatalf("old canary must remain: %+v, %v", current, err)
		}
		if err := projlock.Check(svc.db, 1); err == nil {
			t.Fatal("missing canary checkpoint")
		}
	})
}

func TestRegistryFor_BoundProject_RendersImage(t *testing.T) {
	svc, _ := setupRouting(t)
	ctx := context.Background()
	registry, err := svc.ci.SaveRegistry(ctx, 0, ci.SaveRegistryInput{
		Name: "local-fixture", Type: "harbor", Address: "registry.example.invalid/team", Credential: "test:dummy",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.db.Model(&projects.Project{}).Where("id = ?", 1).Update("registry_id", registry.ID).Error; err != nil {
		t.Fatal(err)
	}
	var bound string
	if err = svc.db.Table("projects").Select("registries.address").Joins("JOIN registries ON registries.id=projects.registry_id").Where("projects.id = ?", 1).Scan(&bound).Error; err != nil || bound != registry.Address {
		t.Fatal("fixture binding failed", err)
	}
	binding, err := svc.registryFor(ctx, 1)
	if err != nil || !binding.HasCred {
		t.Fatalf("binding: %v", err)
	}
	image := binding.imageFor("demo", "v1")
	_, _, err = resources.RenderComposeEnv("services:\n  server:\n    image: PLATFORM_IMAGE\n", "demo-prod-blue", image, "prod")
	if err != nil || image != bound+"/demo:v1" {
		t.Errorf("REG: bound=%q image=%q render=%v", bound, image, err)
	}
}

func TestRollback_BlueGreen_PreservesOrigin(t *testing.T) {
	svc, _ := setupRouting(t)
	old := Release{ProjectID: 1, EnvType: "prod", Tag: "v1", Status: ReleaseSuccess, Runtime: "compose", ServerID: 1}
	if err := svc.db.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	r, err := svc.Rollback(context.Background(), old.ID, "tester")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 250; i++ {
		var out Release
		if err := svc.db.First(&out, r.ID).Error; err != nil {
			t.Fatal(err)
		}
		if out.Status == ReleaseRunning {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if out.Status != ReleaseSuccess {
			t.Fatal(out.Output)
		}
		if out.RollbackOf == nil || *out.RollbackOf != old.ID {
			t.Errorf("ROLLBACK: original=%d result=%d status=%s rollback_of=%v", old.ID, out.ID, out.Status, out.RollbackOf)
		}
		return
	}
	t.Fatal("timeout waiting for rollback")
}

func TestExecute_ChangedBinding_StopsBeforeDeployment(t *testing.T) {
	// Arrange
	svc, d := setupRouting(t)
	in := ReleaseInput{ProjectID: 1, EnvType: "prod", Tag: "v1",
		ExpectedTarget: &ReleaseTarget{ServerID: 99, Runtime: "compose"}}
	// Act
	_, err := svc.Execute(t.Context(), in, "tester")
	// Assert
	if err == nil || !strings.Contains(err.Error(), "部署目标已变更") || len(d.deployed) > 0 {
		t.Fatalf("deployment should be stopped, err=%v", err)
	}
}

func TestExecute_CanarySuccess_ActivatesCandidateBeforeCleanup(t *testing.T) {
	// Arrange
	svc, d := setupRouting(t)
	if err := svc.db.Create(&BGState{ProjectID: 1, ActiveColor: ColorBlue, ActiveContainer: "demo-prod-blue-server-1"}).Error; err != nil {
		t.Fatal(err)
	}
	st := CanaryState{ProjectID: 1, Domain: "demo-canary-20261213-a", Container: "demo-canary-20261213-a-server-1"}
	if err := svc.db.Create(&st).Error; err != nil {
		t.Fatal(err)
	}
	in := ReleaseInput{ProjectID: 1, EnvType: "canary", Tag: "canary-20261214-b"}
	// Act
	rel, err := svc.Execute(t.Context(), in, "tester")
	// Assert
	if err != nil || rel.Status != ReleaseSuccess || len(d.confProjs) != 1 || len(d.destroyed) != 1 || d.destroyed[0] != st.Domain {
		t.Fatalf("canary activation failed: %+v, %v", rel, err)
	}
	if err := projlock.Check(svc.db, 1); err != nil {
		t.Fatal(err)
	}
	again, err := svc.Execute(t.Context(), in, "tester")
	if err != nil || again.Status != ReleaseFailed || len(d.deployed) != 1 {
		t.Fatalf("same tag must not rebuild active domain: %v, %v", again, err)
	}
}

func TestBlueGreen_QueuedTargetChanged_StopsBeforeDeployment(t *testing.T) {
	svc, d := setupRouting(t)
	if err := svc.db.Model(&projects.EnvTarget{}).Where("project_id = ? AND env_type = ?", 1, "prod").Update("server_id", 2).Error; err != nil {
		t.Fatal(err)
	}
	// runBG 模拟已按主机 1 受理的任务。
	rel, err := runBG(t, svc, &projectRow{Name: "demo"}, ReleaseInput{ProjectID: 1, EnvType: "prod", Tag: "v1"})
	if err != nil || rel.Status != ReleaseFailed || !strings.Contains(rel.Output, "目标已变更") || len(d.deployed) != 0 {
		t.Fatalf("changed target: %+v, %v, deployed=%v", rel, err, d.deployed)
	}
}

func TestRelease_ReloadWithoutProof_KeepsBothDomains(t *testing.T) {
	for _, scenario := range []string{"prod", "canary", "promote"} {
		t.Run(scenario, func(t *testing.T) {
			// Arrange
			svc, d := setupRouting(t)
			blue := BGState{ProjectID: 1, ActiveColor: ColorBlue, ActiveContainer: "demo-prod-blue-server-1"}
			old := CanaryState{ProjectID: 1, Domain: "demo-canary-previous", Container: "demo-canary-previous-server-1"}
			for _, row := range []any{&blue, &old} {
				if err := svc.db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			d.probeOutput = "reload ok"
			// Act
			var rel *Release
			var err error
			in := ReleaseInput{ProjectID: 1, EnvType: scenario, Tag: "v1"}
			switch scenario {
			case "prod":
				rel, err = runBG(t, svc, &projectRow{ID: 1, Name: "demo"}, in)
			case "canary":
				in.Tag = "canary-20261214-b"
				rel, err = svc.Execute(t.Context(), in, "tester")
			case "promote":
				err = svc.Promote(t.Context(), 1, "tester")
			}
			// Assert
			if scenario == "promote" {
				if err == nil {
					t.Fatal("无探测证明时转正成功")
				}
			} else if err != nil || rel.Status != ReleaseFailed {
				t.Fatalf("未确认入口就成功: %+v %v", rel, err)
			}
			if len(d.probeScripts) != 1 || len(d.destroyed) != 0 || projlock.Check(svc.db, 1) == nil {
				t.Fatalf("缺少保护: 探测 %d 次，清理 %v", len(d.probeScripts), d.destroyed)
			}
			var current BGState
			var gray CanaryState
			if err := svc.db.First(&current, 1).Error; err != nil {
				t.Fatal(err)
			}
			if err := svc.db.First(&gray, 1).Error; err != nil {
				t.Fatal(err)
			}
			if current.ActiveContainer != blue.ActiveContainer || gray.Domain != old.Domain {
				t.Fatalf("未确认就修改状态: %+v %+v", current, gray)
			}
		})
	}
}

func TestRelease_InvalidProbe_StopsBeforeSwitch(t *testing.T) {
	for _, url := range []string{"unconfigured", "http://canary-test.demo.local:18999/", "http://example.org:18999/"} {
		t.Run(url, func(t *testing.T) {
			// Arrange
			svc, d := setupRouting(t)
			d.probeURL = url
			in := ReleaseInput{ProjectID: 1, EnvType: "prod", Tag: "v1"}
			// Act
			r, err := runBG(t, svc, &projectRow{ID: 1, Name: "demo"}, in)
			// Assert
			if err != nil || r.Status != ReleaseFailed || len(d.confProjs) > 0 || projlock.Check(svc.db, 1) != nil {
				t.Fatalf("探测预检失败仍尝试切流: %+v %v", r, err)
			}
		})
	}
}

func TestRelease_FirstCanaryWithoutSplit_ProbesOnlyProduction(t *testing.T) {
	for _, draft := range []bool{false, true} {
		// Arrange
		svc, d := setupRouting(t)
		in := ReleaseInput{ProjectID: 1, EnvType: "canary", Tag: "canary-20261214-b"}
		if draft {
			_, err := svc.canary.(*canary.Service).Create(t.Context(), 1, canary.SavePolicyInput{
				Type: canary.TypeHeader, HeaderKey: "X-Preview", HeaderValue: "draft-only", BoundTag: in.Tag,
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		// Act
		r, err := svc.Execute(t.Context(), in, "tester")
		// Assert
		if err != nil || r.Status != ReleaseSuccess || len(d.destroyed) != 0 || len(d.probeScripts) != 1 {
			t.Fatalf("首次灰度未成功: %+v %v", r, err)
		}
		if !strings.Contains(d.probeScripts[0], "demo-prod-server-1") || strings.Contains(d.confContent, "draft-only") ||
			strings.Contains(d.confContent, "demo-canary-upstream") {
			t.Fatalf("无分流时不应引用灰度候选: %s", d.confContent)
		}
		var active CanaryState
		if err := svc.db.First(&active, 1).Error; err != nil || active.Domain != "demo-"+in.Tag {
			t.Fatalf("未记录灰度候选: %+v %v", active, err)
		}
	}
}

func TestExecute_AsyncCanary_ReturnsBeforeLockAndRechecksTarget(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name := "completes"
		if changed {
			name = "changed target"
		}
		t.Run(name, func(t *testing.T) {
			// Arrange
			svc, d := setupRouting(t)
			state := BGState{ProjectID: 1, ActiveColor: ColorBlue, ActiveContainer: "demo-prod-blue-1"}
			if err := svc.db.Create(&state).Error; err != nil {
				t.Fatal(err)
			}
			unlock := projlock.Lock(1)
			in := ReleaseInput{ProjectID: 1, EnvType: "canary", Tag: "canary-20261214-b", Async: true}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var accepted *Release
			var executeErr error
			ready := make(chan struct{})

			// Act
			go func() {
				accepted, executeErr = svc.Execute(ctx, in, "tester")
				close(ready)
			}()
			select {
			case <-ready:
			case <-time.After(5 * time.Second):
				unlock()
				t.Fatal("request waited on the deployment lock")
			}
			cancel()
			if executeErr != nil || accepted == nil || accepted.ID == 0 || accepted.Status != ReleaseRunning {
				unlock()
				t.Fatalf("invalid receipt: %+v, %v", accepted, executeErr)
			}
			if changed {
				err := svc.db.Model(&projects.EnvTarget{}).Where("env_type = ?", "canary").Update("server_id", 2).Error
				if err != nil {
					unlock()
					t.Fatal(err)
				}
			}
			unlock()

			// Assert
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				var got Release
				if err := svc.db.First(&got, accepted.ID).Error; err != nil {
					t.Fatal(err)
				}
				if got.Status == ReleaseRunning {
					time.Sleep(10 * time.Millisecond)
					continue
				}
				if accepted.Status != ReleaseRunning {
					t.Fatal("background execution changed the response")
				}
				if changed {
					if got.Status != ReleaseFailed || !strings.Contains(got.Output, "目标已变更") || len(d.deployed) != 0 {
						t.Fatalf("expected refusal before deployment: %+v", got)
					}
				} else if got.Status != ReleaseSuccess || len(d.deployed) != 1 {
					t.Fatalf("expected one successful deployment: %+v", got)
				}
				return
			}
			t.Fatal("asynchronous canary did not finish")
		})
	}
}

func TestFinishInterrupted_Restart_PreservesRouteEvidenceAndTerminalReleases(t *testing.T) {
	// Arrange
	svc, _ := setupRouting(t)
	rows := []Release{
		{ProjectID: 1, Runtime: "compose", EnvType: "canary", Status: ReleaseRunning, Output: "original"},
		{ProjectID: 1, Runtime: "compose", EnvType: "prod", Status: ReleaseRunning},
		{ProjectID: 1, Runtime: "compose", EnvType: "prod", Status: ReleaseSuccess},
		{ProjectID: 1, Runtime: "k3s", EnvType: "canary", Status: ReleaseRunning},
	}
	if err := svc.db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	pending := projlock.Pending{ProjectID: 1, ServerID: 1, ReleaseID: rows[0].ID, Operation: "canary"}
	if err := svc.db.Create(&pending).Error; err != nil {
		t.Fatal(err)
	}

	// Act
	for range 2 {
		if err := FinishInterrupted(svc.db); err != nil {
			t.Fatal(err)
		}
	}

	// Assert
	var got []Release
	if err := svc.db.Order("id").Find(&got).Error; err != nil || len(got) != len(rows) {
		t.Fatalf("read releases: %v, count=%d", err, len(got))
	}
	if got[0].Status != ReleaseFailed || got[1].Status != ReleaseFailed ||
		!strings.Contains(got[0].Output, "original") || strings.Count(got[0].Output, "平台重启") != 1 {
		t.Fatalf("lost interruption evidence: %+v", got)
	}
	if got[2].Status != ReleaseSuccess || got[3].Status != ReleaseRunning || projlock.Check(svc.db, 1) == nil {
		t.Fatal("unrelated status or route protection changed")
	}
}
