// 职责: 实现 chatgpt.com sentinel 的 proof-of-work token 求解（/backend-api/sentinel/chat-requirements）。
// 关联文件:
//
//	llm/transformer/openai/codex/web_image.go
//	llm/transformer/openai/codex/web_image_turnstile.go
//
// 注意事项:
//
//	移植自 chatgpt2api utils/pow.py。PoW 数组的序列化字节必须与本地哈希输入完全一致；
//	服务端校验的是 sha3_512(seed + base64(config)) 的前缀，自身一致即可，不要求与上游脚本逐字节相同。
package codex

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/sha3"
)

const defaultPowScript = "https://chatgpt.com/backend-api/sentinel/sdk.js"

var (
	powScriptSrcRe = regexp.MustCompile(`<script[^>]*\ssrc="([^"]+)"`)
	powDataBuildRe = regexp.MustCompile(`<html[^>]*data-build="([^"]*)"`)
	powBuildInSrc  = regexp.MustCompile(`c/[^/]*/_`)
)

var powCores = []int64{8, 16, 24, 32}

var powScreenResolutions = [][2]int64{
	{1920, 1080}, {1440, 900}, {2560, 1440}, {3840, 2160},
}

var powDocumentKeys = []string{
	"__reactContainer$fzelfjyxej8", "_reactListening5dehydibo78", "location",
}

var powNavigatorKeys = []string{
	"registerProtocolHandler−function registerProtocolHandler() { [native code] }",
	"storage−[object StorageManager]",
	"locks−[object LockManager]",
	"appCodeName−Mozilla",
	"permissions−[object Permissions]",
	"share−function share() { [native code] }",
	"webdriver−false",
	"managed−[object NavigatorManagedData]",
	"canShare−function canShare() { [native code] }",
	"vendor−Google Inc.",
	"mediaDevices−[object MediaDevices]",
	"vibrate−function vibrate() { [native code] }",
	"storageBuckets−[object StorageBucketManager]",
	"mediaCapabilities−[object MediaCapabilities]",
	"cookieEnabled−true",
	"virtualKeyboard−[object VirtualKeyboard]",
	"product−Gecko",
	"presentation−[object Presentation]",
	"onLine−true",
	"mimeTypes−[object MimeTypeArray]",
	"credentials−[object CredentialsContainer]",
	"serviceWorker−[object ServiceWorkerContainer]",
	"keyboard−[object Keyboard]",
	"gpu−[object GPU]",
	"doNotTrack",
	"serial−[object Serial]",
	"pdfViewerEnabled−true",
	"language−zh-CN",
	"geolocation−[object Geolocation]",
	"userAgentData−[object NavigatorUAData]",
	"getUserMedia−function getUserMedia() { [native code] }",
	"sendBeacon−function sendBeacon() { [native code] }",
	"hardwareConcurrency−32",
	"windowControlsOverlay−[object WindowControlsOverlay]",
}

var powWindowKeys = []string{
	"0", "window", "self", "document", "name", "location", "customElements",
	"history", "navigation", "innerWidth", "innerHeight", "scrollX", "scrollY",
	"visualViewport", "screenX", "screenY", "outerWidth", "outerHeight",
	"devicePixelRatio", "screen", "chrome", "navigator", "onresize", "performance",
	"crypto", "indexedDB", "sessionStorage", "localStorage", "scheduler", "alert",
	"atob", "btoa", "fetch", "matchMedia", "postMessage", "queueMicrotask",
	"requestAnimationFrame", "setInterval", "setTimeout", "caches", "__NEXT_DATA__",
	"__BUILD_MANIFEST", "__NEXT_PRELOADREADY",
}

func powRandFloat() float64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return float64(binary.LittleEndian.Uint64(b[:])>>11) / (1 << 53)
}

func powPick[T any](items []T) T {
	if len(items) == 0 {
		var zero T
		return zero
	}
	return items[int(powRandFloat()*float64(len(items)))%len(items)]
}

// parsePowResources extracts the sentinel script srcs and the build identifier
// from the chatgpt.com bootstrap HTML.
func parsePowResources(htmlContent string) ([]string, string) {
	var sources []string
	dataBuild := ""
	for _, match := range powScriptSrcRe.FindAllStringSubmatch(htmlContent, -1) {
		src := html.UnescapeString(match[1])
		sources = append(sources, src)
		if dataBuild == "" {
			if m := powBuildInSrc.FindString(src); m != "" {
				dataBuild = m
			}
		}
	}
	if len(sources) == 0 {
		sources = []string{defaultPowScript}
	}
	if dataBuild == "" {
		if m := powDataBuildRe.FindStringSubmatch(htmlContent); len(m) > 1 {
			dataBuild = html.UnescapeString(m[1])
		}
	}
	return sources, dataBuild
}

func powLegacyParseTime() string {
	est := time.FixedZone("EST", -5*3600)
	return time.Now().In(est).Format("Mon Jan 02 2006 15:04:05") + " GMT-0500 (Eastern Standard Time)"
}

// buildPowConfig mirrors chatgpt2api utils/pow.py build_pow_config: a 25-element
// array where index 3 and 9 are placeholders replaced per iteration.
func buildPowConfig(userAgent string, scriptSources []string, dataBuild string) []any {
	res := powPick(powScreenResolutions)
	perfCounterMS := float64(time.Now().UnixNano()) / 1e6
	return []any{
		res[0] + res[1],
		powLegacyParseTime(),
		int64(4294705152),
		int64(1),
		userAgent,
		powPick(scriptSources),
		dataBuild,
		"en-US",
		"en-US,es-US,en,es",
		powRandFloat(),
		powPick(powNavigatorKeys),
		powPick(powDocumentKeys),
		powPick(powWindowKeys),
		perfCounterMS,
		uuid.NewString(),
		"",
		powPick(powCores),
		float64(time.Now().UnixMilli()) - perfCounterMS,
		int64(0), int64(0), int64(0), int64(0), int64(0), int64(0),
		int64(0), // 0 = edge/chrome, 1 = firefox
	}
}

func marshalPowConfig(config []any) ([]byte, error) {
	// encoding/json already emits compact output without spaces. Disable the
	// default HTML escaping so characters like <, > and & keep their literal
	// UTF-8 form, matching Python's json.dumps(ensure_ascii=False) behavior
	// for this payload shape.
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(config); err != nil {
		return nil, err
	}
	out := sb.String()
	return []byte(strings.TrimRight(out, "\n")), nil
}

// solveProofToken brute-forces index i such that
// sha3_512(seed + base64(json_config))[:diff_len] <= target.
func solveProofToken(seed, difficulty, userAgent string, scriptSources []string, dataBuild string, limit int) (string, error) {
	target, err := hex.DecodeString(difficulty)
	if err != nil || len(target) == 0 {
		return "", fmt.Errorf("invalid pow difficulty: %q", difficulty)
	}
	diffLen := len(difficulty) / 2
	if diffLen <= 0 {
		diffLen = len(target)
	}
	if limit <= 0 {
		limit = 500000
	}
	config := buildPowConfig(userAgent, scriptSources, dataBuild)
	seedBytes := []byte(seed)
	for i := 0; i < limit; i++ {
		config[3] = int64(i)
		config[9] = int64(i >> 1)
		raw, err := marshalPowConfig(config)
		if err != nil {
			return "", err
		}
		encoded := base64.StdEncoding.EncodeToString(raw)
		h := sha3.New512()
		h.Write(seedBytes)
		h.Write([]byte(encoded))
		digest := h.Sum(nil)
		if compareBytes(digest[:diffLen], target[:diffLen]) <= 0 {
			return "gAAAAAB" + encoded, nil
		}
	}
	return "", fmt.Errorf("failed to solve proof token: difficulty=%s", difficulty)
}

func compareBytes(a, b []byte) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

// buildLegacyRequirementsToken produces the "p" token for
// /backend-api/sentinel/chat-requirements/prepare.
func buildLegacyRequirementsToken(userAgent string, scriptSources []string, dataBuild string) (string, error) {
	raw, err := marshalPowConfig(buildPowConfig(userAgent, scriptSources, dataBuild))
	if err != nil {
		return "", err
	}
	return "gAAAAAC" + base64.StdEncoding.EncodeToString(raw), nil
}
