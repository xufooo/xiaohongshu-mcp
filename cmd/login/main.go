package main

import (
	"context"
	"encoding/json"
	"flag"
	"os"

	"github.com/go-rod/rod"
	"github.com/sirupsen/logrus"
	"github.com/xpzouying/xiaohongshu-mcp/browser"
	"github.com/xpzouying/xiaohongshu-mcp/configs"
	"github.com/xpzouying/xiaohongshu-mcp/cookies"
	"github.com/xpzouying/xiaohongshu-mcp/xiaohongshu"
)

func main() {
	var (
		binPath string // 浏览器二进制文件路径
	)
	flag.StringVar(&binPath, "bin", "", "浏览器二进制文件路径")
	flag.Parse()
	if binPath == "" {
		binPath = os.Getenv("ROD_BROWSER_BIN")
	}
	configs.SetBinPath(binPath)
	profileDir, persistent := configs.ResolveBrowserProfileDir()
	configs.SetProfileDir(profileDir)
	configs.SetBrowserProfilePersistent(persistent)
	configs.SetBrowserMode(os.Getenv("XHS_BROWSER_MODE"))
	configs.SetBrowserUserAgent(os.Getenv("XHS_BROWSER_USER_AGENT"))
	configs.SetBrowserExtraArgs(configs.BrowserExtraArgsFromEnv())

	// 登录浏览器与服务浏览器使用同一 seed 解析规则，避免登录时一种画像、正式运行另一种。
	// 仅在 Cloak 且未配置显式 UA 时解析并持久化（fingerprint 跳过时不得落盘）。
	if configs.UseCloakBrowser() && configs.GetBrowserUserAgent() == "" {
		cookieLoader := cookies.NewLoadCookie(cookies.GetCookiesFilePath())
		configs.SetFingerprintSeed(configs.ResolveFingerprintSeed(cookieLoader))
	}

	// 登录的时候，需要界面，所以不能无头模式
	b, err := browser.NewBrowser(
		context.Background(),
		false,
		browser.WithBinPath(binPath),
		browser.WithUserAgent(configs.GetBrowserUserAgent()),
		browser.WithProfileDir(configs.GetProfileDir()),
		browser.WithCloakBrowser(configs.UseCloakBrowser()),
		browser.WithCloakLauncherProfile(configs.CloakLauncherProfile()),
		browser.WithExtraArgs(configs.GetBrowserExtraArgs()),
		browser.WithFingerprintSeed(configs.FingerprintSeed()),
		browser.WithLanguage(configs.BrowserLanguage()),
	)
	if err != nil {
		logrus.Fatalf("failed to start browser: %v", err)
	}
	defer b.Close()

	page := b.NewPage()
	defer page.Close()

	action := xiaohongshu.NewLogin(page)

	status, err := action.CheckLoginStatus(context.Background())
	if err != nil {
		logrus.Fatalf("failed to check login status: %v", err)
	}

	logrus.Infof("当前登录状态: %v", status)

	if status {
		return
	}

	// 开始登录流程
	logrus.Info("开始登录流程...")
	if err = action.Login(context.Background()); err != nil {
		logrus.Fatalf("登录失败: %v", err)
	} else {
		if err := saveCookies(page.Rod); err != nil {
			logrus.Fatalf("failed to save cookies: %v", err)
		}
	}

	// 再次检查登录状态确认成功
	status, err = action.CheckLoginStatus(context.Background())
	if err != nil {
		logrus.Fatalf("failed to check login status after login: %v", err)
	}

	if status {
		logrus.Info("登录成功！")
	} else {
		logrus.Error("登录流程完成但仍未登录")
	}

}

func saveCookies(page *rod.Page) error {
	cks, err := page.Browser().GetCookies()
	if err != nil {
		return err
	}

	data, err := json.Marshal(cks)
	if err != nil {
		return err
	}

	cookieLoader := cookies.NewLoadCookie(cookies.GetCookiesFilePath())
	return cookieLoader.SaveCookies(data)
}
