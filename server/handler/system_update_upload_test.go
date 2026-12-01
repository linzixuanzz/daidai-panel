package handler

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"daidai-panel/config"
	"daidai-panel/service"
	"daidai-panel/testutil"

	"github.com/gin-gonic/gin"
)

// #189（v4.0.5）：二进制部署上传更新包。只认与最新 Release 本机平台附件 SHA-256 一致的包，上传后要验证密码。

const panelUpdateUploadTestPassword = "Upload-pass-123"

// setupPanelUpdateUploadTest 准备测试环境：清掉会把方案带去 Docker / Watchtower 的环境变量、重置更新状态，
// 返回路由、管理员令牌和本机平台的更新包名（本机平台没有二进制包时直接跳过）。
func setupPanelUpdateUploadTest(t *testing.T, username string) (*gin.Engine, string, string) {
	t.Helper()
	testutil.SetupTestEnv(t)
	assetName, _, err := resolveBinaryReleaseTarget(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skipf("平台 %s/%s 没有二进制更新包: %v", runtime.GOOS, runtime.GOARCH, err)
	}
	for _, key := range []string{"PANEL_UPDATE_MANAGER", "WATCHTOWER_HTTP_API_URL", "WATCHTOWER_HTTP_API_TOKEN", "IMAGE_NAME", "CONTAINER_NAME"} {
		t.Setenv(key, "")
	}
	panelUpdater = newPanelUpdateManager()
	t.Cleanup(func() { panelUpdater = newPanelUpdateManager() })

	user := testutil.MustCreateLoginUser(t, username, "admin", panelUpdateUploadTestPassword)
	token := testutil.MustCreateAccessToken(t, user.Username, user.Role)

	engine := gin.New()
	NewSystemHandler().RegisterRoutes(engine.Group("/api/v1"))
	return engine, token, assetName
}

// servePanelUpdateTestRelease 起一个假的 GitHub Release 接口，本机平台附件的 digest 取 assetContent 的 SHA-256。
func servePanelUpdateTestRelease(t *testing.T, assetName string, assetContent []byte) *atomic.Int32 {
	t.Helper()
	sum := sha256.Sum256(assetContent)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(panelReleaseInfo{
			TagName: "v9.9.9",
			Assets: []panelReleaseAsset{{
				Name:               assetName,
				BrowserDownloadURL: "https://example.com/" + assetName,
				Digest:             "sha256:" + hex.EncodeToString(sum[:]),
			}},
		})
	}))
	t.Cleanup(server.Close)
	previous := latestPanelReleaseAPI
	latestPanelReleaseAPI = server.URL
	t.Cleanup(func() { latestPanelReleaseAPI = previous })
	return &hits
}

// buildPanelUpdateTestArchive 按附件名造一个只含说明文件的小更新包（.zip 或 .tar.gz），里面故意没有面板程序。
func buildPanelUpdateTestArchive(t *testing.T, assetName string) []byte {
	t.Helper()
	var raw bytes.Buffer
	if strings.HasSuffix(assetName, ".zip") {
		zipWriter := zip.NewWriter(&raw)
		entry, err := zipWriter.Create("README.txt")
		if err != nil {
			t.Fatalf("create zip entry: %v", err)
		}
		_, _ = entry.Write([]byte("not a panel binary"))
		if err := zipWriter.Close(); err != nil {
			t.Fatalf("close zip: %v", err)
		}
		return raw.Bytes()
	}
	gzipWriter := gzip.NewWriter(&raw)
	tarWriter := tar.NewWriter(gzipWriter)
	content := []byte("not a panel binary")
	if err := tarWriter.WriteHeader(&tar.Header{Name: "README.txt", Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	_, _ = tarWriter.Write(content)
	if err := tarWriter.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return raw.Bytes()
}

func postPanelUpdateUpload(t *testing.T, engine *gin.Engine, token, password, filename string, content []byte) (int, map[string]interface{}) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("password", password)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	_, _ = part.Write(content)
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/system/update/upload", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	payload := map[string]interface{}{}
	_ = json.Unmarshal(rec.Body.Bytes(), &payload)
	return rec.Code, payload
}

// assertNoPanelUpdateUploadLeftover 被拒的上传不能在数据目录里留下临时文件。
func assertNoPanelUpdateUploadLeftover(t *testing.T) {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(config.C.Data.Dir, ".panel-update-upload-*"))
	if len(matches) != 0 {
		t.Fatalf("被拒的上传应当删掉临时文件，实际留下 %v", matches)
	}
}

func TestUploadPanelUpdateRejectsNonBinaryDeployment(t *testing.T) {
	engine, token, assetName := setupPanelUpdateUploadTest(t, "upload-docker-admin")
	archive := buildPanelUpdateTestArchive(t, assetName)
	hits := servePanelUpdateTestRelease(t, assetName, archive)
	// Watchtower 托管 = Docker 部署
	t.Setenv("PANEL_UPDATE_MANAGER", "watchtower")
	t.Setenv("IMAGE_NAME", "linzixuanzz/daidai-panel:latest")

	code, payload := postPanelUpdateUpload(t, engine, token, panelUpdateUploadTestPassword, assetName, archive)
	if code != http.StatusBadRequest || !strings.Contains(payload["error"].(string), "Docker 部署不支持上传更新包") {
		t.Fatalf("Docker 部署应当被拒并说明更新方式，实际 %d %v", code, payload)
	}
	if hits.Load() != 0 {
		t.Fatal("明确不是二进制部署时不应去请求 GitHub Release")
	}
	assertNoPanelUpdateUploadLeftover(t)
	if status := panelUpdater.snapshotCopy().Status; status != "idle" {
		t.Fatalf("被拒时不应启动更新，实际状态 %s", status)
	}
}

func TestUploadPanelUpdateRejectsWrongPassword(t *testing.T) {
	engine, token, assetName := setupPanelUpdateUploadTest(t, "upload-password-admin")
	archive := buildPanelUpdateTestArchive(t, assetName)
	hits := servePanelUpdateTestRelease(t, assetName, archive)

	code, payload := postPanelUpdateUpload(t, engine, token, "", assetName, archive)
	if code != http.StatusBadRequest || payload["code"] != "password_required" {
		t.Fatalf("不带密码应当被拒，实际 %d %v", code, payload)
	}
	code, payload = postPanelUpdateUpload(t, engine, token, "wrong-pass-1", assetName, archive)
	if code != http.StatusBadRequest || payload["code"] != "invalid_password" {
		t.Fatalf("密码错误应当被拒，实际 %d %v", code, payload)
	}
	if hits.Load() != 0 {
		t.Fatal("身份验证没过时不应去请求 GitHub Release")
	}
	assertNoPanelUpdateUploadLeftover(t)
	if status := panelUpdater.snapshotCopy().Status; status != "idle" {
		t.Fatalf("被拒时不应启动更新，实际状态 %s", status)
	}
}

func TestUploadPanelUpdateRejectsWhenReleaseUnavailable(t *testing.T) {
	engine, token, assetName := setupPanelUpdateUploadTest(t, "upload-release-admin")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(server.Close)
	previous := latestPanelReleaseAPI
	latestPanelReleaseAPI = server.URL
	t.Cleanup(func() { latestPanelReleaseAPI = previous })

	code, payload := postPanelUpdateUpload(t, engine, token, panelUpdateUploadTestPassword, assetName, buildPanelUpdateTestArchive(t, assetName))
	message, _ := payload["error"].(string)
	if code != http.StatusBadRequest || !strings.Contains(message, "获取最新版本信息失败") || !strings.Contains(message, "GitHub Token") {
		t.Fatalf("拿不到 Release 时应当拒绝并提示 GitHub Token，实际 %d %v", code, payload)
	}
	assertNoPanelUpdateUploadLeftover(t)
	if status := panelUpdater.snapshotCopy().Status; status != "idle" {
		t.Fatalf("被拒时不应启动更新，实际状态 %s", status)
	}
}

func TestUploadPanelUpdateRejectsDigestMismatch(t *testing.T) {
	engine, token, assetName := setupPanelUpdateUploadTest(t, "upload-digest-admin")
	servePanelUpdateTestRelease(t, assetName, []byte("the real release asset"))

	code, payload := postPanelUpdateUpload(t, engine, token, panelUpdateUploadTestPassword, assetName, buildPanelUpdateTestArchive(t, assetName))
	message, _ := payload["error"].(string)
	if code != http.StatusBadRequest || !strings.Contains(message, "上传的文件与最新版 v9.9.9 的 "+assetName+" 校验值不一致") {
		t.Fatalf("校验值不一致应当被拒并写明应下载的文件，实际 %d %v", code, payload)
	}
	assertNoPanelUpdateUploadLeftover(t)
	if status := panelUpdater.snapshotCopy().Status; status != "idle" {
		t.Fatalf("被拒时不应启动更新，实际状态 %s", status)
	}
}

// 校验值一致时跳过下载、从解压开始走在线更新的同一套流程。包里故意没有面板程序，
// 所以流程会停在「找目标程序」这一步，不会真的去启动替换脚本、退出进程。
func TestUploadPanelUpdateEntersExtractWhenDigestMatches(t *testing.T) {
	engine, token, assetName := setupPanelUpdateUploadTest(t, "upload-ok-admin")
	archive := buildPanelUpdateTestArchive(t, assetName)
	servePanelUpdateTestRelease(t, assetName, archive)

	code, payload := postPanelUpdateUpload(t, engine, token, panelUpdateUploadTestPassword, "renamed-by-browser"+filepath.Ext(assetName), archive)
	if code != http.StatusOK {
		t.Fatalf("校验值一致时应当开始更新，实际 %d %v", code, payload)
	}

	deadline := time.Now().Add(10 * time.Second)
	var snapshot panelUpdateStatusSnapshot
	for time.Now().Before(deadline) {
		snapshot = panelUpdater.snapshotCopy()
		if snapshot.Status == "failed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if snapshot.Status != "failed" || !strings.Contains(snapshot.Error, "更新包中未找到目标程序") {
		t.Fatalf("应当走到解压后的「找目标程序」这一步，实际 %#v", snapshot)
	}
	if snapshot.DeploymentType != panelUpdateDeploymentBinary || snapshot.ReleaseVersion != "9.9.9" {
		t.Fatalf("更新状态应当带上二进制方案与目标版本，实际 %#v", snapshot)
	}

	// 上传的包被挪进了本次工作目录（按附件名保存），并且已经解压过。
	archives, _ := filepath.Glob(filepath.Join(config.C.Data.Dir, "updates", "panel-*", assetName))
	if len(archives) != 1 {
		t.Fatalf("上传的包应当挪进工作目录，实际 %v", archives)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(archives[0]), "extract", "README.txt")); err != nil {
		t.Fatalf("更新包应当已经解压: %v", err)
	}
	assertNoPanelUpdateUploadLeftover(t)

	audits := auditRowsInternal(t, service.AuditSystemUpdate)
	if len(audits) != 1 || !strings.Contains(audits[0].Detail, "上传更新包") || !strings.Contains(audits[0].Detail, "v9.9.9") {
		t.Fatalf("应当记一条写明上传更新包与目标版本的审计，实际 %+v", audits)
	}
}
