// Command taros is the TarOS service entrypoint. Run without
// arguments to start the web server, or `taros setup` once to create
// the admin credentials — see docs/09-deployment.md §9.2.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/tarkiman/taros/internal/appmeta"
	"github.com/tarkiman/taros/internal/auth"
	"github.com/tarkiman/taros/internal/bootlog"
	"github.com/tarkiman/taros/internal/collector"
	"github.com/tarkiman/taros/internal/config"
	"github.com/tarkiman/taros/internal/docker"
	"github.com/tarkiman/taros/internal/fileexplorer"
	"github.com/tarkiman/taros/internal/foldershortcuts"
	"github.com/tarkiman/taros/internal/gateway"
	"github.com/tarkiman/taros/internal/notify"
	"github.com/tarkiman/taros/internal/quicklinks"
	"github.com/tarkiman/taros/internal/sharing"
	"github.com/tarkiman/taros/internal/storage"
	"github.com/tarkiman/taros/internal/store"
	"github.com/tarkiman/taros/internal/terminal"
	"github.com/tarkiman/taros/internal/web"
	"github.com/tarkiman/taros/internal/wifi"
)

// version is set at build time via -ldflags "-X main.version=vX.Y.Z" (see
// .github/workflows/release.yml) — "dev" for a plain local `go build`.
var version = "dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println("taros " + version)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "setup" {
		runSetup(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "passwd" {
		runPasswd(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "storage-status" {
		runStorageStatus()
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "sharing-status" {
		runSharingStatus()
		return
	}
	runServer(os.Args[1:])
}

func runServer(args []string) {
	fs := flag.NewFlagSet("taros", flag.ExitOnError)
	configPath := fs.String("config", "./config.yaml", "path to config.yaml")
	_ = fs.Parse(args)

	cfg, err := config.Load(*configPath)
	if err != nil {
		slog.Error("load config", "err", err)
		os.Exit(1)
	}

	creds, err := auth.LoadCredentials(cfg.Auth.CredentialsFile)
	if err != nil {
		slog.Error("load credentials — run `taros setup` first", "err", err)
		os.Exit(1)
	}

	sessions := auth.NewSessionStore(time.Duration(cfg.Auth.SessionIdleTimeoutMin) * time.Minute)
	rateLimiter := auth.NewLoginRateLimiter(cfg.Auth.LoginRateLimitAttempts, time.Duration(cfg.Auth.LoginRateLimitWindowSec)*time.Second)

	fastInterval := time.Duration(cfg.Polling.CPUMemNetIntervalSec) * time.Second
	metricsStore := store.New(15*time.Minute, map[string]time.Duration{
		store.SeriesCPUTotalPercent:   fastInterval,
		store.SeriesMemUsedPercent:    fastInterval,
		store.SeriesDiskReadBytesSec:  fastInterval,
		store.SeriesDiskWriteBytesSec: fastInterval,
		store.SeriesTempMaxCelsius:    time.Duration(cfg.Polling.TempIntervalSec) * time.Second,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// internal/collector reads /proc directly (no gopsutil, see its
	// package doc) — that only exists on Linux. Starting it anyway on
	// e.g. macOS wouldn't crash (every read failure is already handled
	// gracefully, see internal/collector), but it would spin forever
	// logging failed /proc reads for a feature the UI is about to tell
	// the user isn't available anyway (web.Deps.SystemMonitoringSupported,
	// checked by handleMetricsStream/History/Processes) — better to just
	// not start it.
	systemMonitoringSupported := runtime.GOOS == "linux"
	if systemMonitoringSupported {
		coll := collector.New(metricsStore)
		go coll.Run(ctx, collector.Intervals{
			CPUMemNet: fastInterval,
			DiskUsage: time.Duration(cfg.Polling.DiskUsageIntervalSec) * time.Second,
			Temp:      time.Duration(cfg.Polling.TempIntervalSec) * time.Second,
			Proc:      time.Duration(cfg.Polling.ProcIntervalSec) * time.Second,
		})
	} else {
		slog.Warn("monitoring resource sistem (Dashboard/Proses) tidak didukung di OS ini — butuh Linux", "os", runtime.GOOS)
	}

	protectedUnits := make(map[string]bool, len(cfg.Systemd.ProtectedUnits))
	for _, u := range cfg.Systemd.ProtectedUnits {
		protectedUnits[u] = true
	}

	jail, err := fileexplorer.NewJail(cfg.FileExplorer.RootDir, cfg.FileExplorer.Blocklist)
	if err != nil {
		slog.Error("init file explorer jail", "err", err)
		os.Exit(1)
	}
	// Warning, not fatal — read-only rootDir is a valid choice, and the
	// alternative (discovering this only when a user's paste/upload fails)
	// is a worse first experience. See docs/09-deployment.md §9.2.
	if err := jail.CheckWritable(); err != nil {
		slog.Warn("file explorer root mungkin tidak writable oleh user servis ini — upload/paste/rename/delete akan gagal saat dipakai; lihat docs/09-deployment.md §9.2", "err", err)
	}
	jobQueue := fileexplorer.NewJobQueue(cfg.FileExplorer.MaxConcurrentOps, fileexplorer.CopyOptions{
		BufferBytes:         256 * 1024,
		ThrottleBytesPerSec: int64(cfg.FileExplorer.CopyThrottleMBps) * 1024 * 1024,
		SyncEveryBytes:      int64(cfg.FileExplorer.CopySyncEveryMB) * 1024 * 1024,
	})

	// A load failure here (corrupt YAML, unreadable file) is logged, not
	// fatal — this is optional Dashboard customization, not core to the
	// app; falling back to an empty, unsaved store lets the rest of TarOS
	// come up normally instead of the whole service refusing to start over
	// a broken quick-links.yaml.
	appMeta, err := appmeta.Load(cfg.Dashboard.AppsFile)
	if err != nil {
		slog.Warn("gagal load kustomisasi aplikasi, mulai kosong", "path", cfg.Dashboard.AppsFile, "err", err)
		appMeta = appmeta.New(cfg.Dashboard.AppsFile)
	}

	quickLinks, err := quicklinks.Load(cfg.Dashboard.QuickLinksFile)
	if err != nil {
		slog.Warn("gagal load quick links, mulai dengan daftar kosong", "path", cfg.Dashboard.QuickLinksFile, "err", err)
		quickLinks = quicklinks.New(cfg.Dashboard.QuickLinksFile)
	}

	// Same "non-critical, don't block startup" reasoning as quickLinks
	// above — a corrupt notify.yaml just means alerting starts disabled
	// until re-saved from the Settings page, not a service that refuses
	// to start.
	notifySettings, err := notify.Load(cfg.Notify.SettingsFile)
	if err != nil {
		slog.Warn("gagal load pengaturan notifikasi, mulai dengan default (nonaktif)", "path", cfg.Notify.SettingsFile, "err", err)
		notifySettings = notify.New(cfg.Notify.SettingsFile)
	}
	if systemMonitoringSupported {
		notifyMonitor := notify.NewMonitor(metricsStore, notifySettings)
		go notifyMonitor.Run(ctx, 10*time.Second)
	}

	// Boot ledger: one heartbeat a minute, plus a clean-stop marker on
	// graceful shutdown (see below). The next start reads the *absence* of
	// that marker as "the host lost power". Same non-critical, don't-block-
	// startup treatment as the stores above. Linux only (/proc, /sys).
	var bootLedger *bootlog.Ledger
	if systemMonitoringSupported {
		ledger, start, err := bootlog.Open(cfg.BootLog.File, bootSources{metrics: metricsStore})
		if err != nil {
			slog.Warn("gagal membuka riwayat boot, fitur dimatikan", "path", cfg.BootLog.File, "err", err)
		} else {
			bootLedger = ledger
			go ledger.Run(ctx.Done(), time.Minute)
			if start.Crashed {
				slog.Warn("TarOS sebelumnya berhenti tanpa shutdown bersih (crash/kill) di boot yang sama")
			}
			if p := start.PowerLoss; p != nil {
				slog.Warn("boot sebelumnya berakhir tanpa shutdown bersih — kemungkinan listrik terputus", "bootedAt", p.BootedAt, "lastSeen", p.LastSeen)
				go notify.WatchPowerLoss(ctx, notifySettings, notify.PowerLossInfo{
					BootID: p.BootID, BootedAt: p.BootedAt, LastSeen: p.LastSeen, ClockSynced: p.ClockSynced,
					HasMetrics: p.Last.HasMetrics, CPUTempC: p.Last.CPUTempC, NVMeTempC: p.Last.NVMeTempC, HasNVMe: p.Last.HasNVMe,
					Undervoltage: p.Last.Undervoltage, HasUndervolt: p.Last.HasUndervolt,
					CPUPercent: p.Last.CPUPercent, MemPercent: p.Last.MemPercent,
				}, func() { ledger.MarkNotified(p.BootID) })
			}
		}
	}

	// File sharing (Samba management, FTP report). Linux only; usable changes need root,
	// but the read-only status works for anyone.
	var sharingMgr *sharing.Manager
	if runtime.GOOS == "linux" {
		store, err := sharing.LoadStore(cfg.FileSharing.File)
		if err != nil {
			slog.Warn("gagal membuka data berbagi file, mulai kosong", "path", cfg.FileSharing.File, "err", err)
			store = sharing.NewStore(cfg.FileSharing.File)
		}
		sharingMgr = sharing.NewManager(sharing.NewDetector(), store, sharing.PathPolicy{Roots: cfg.FileSharing.AllowedRoots, Denied: cfg.FileSharing.DeniedPaths})
	}

	// External drives (USB flash drives, hard disks, SSDs): found, mounted under
	// storage.mountBase, listed on the dashboard and in the file explorer. Linux only.
	var storageMgr *storage.Manager
	if runtime.GOOS == "linux" && cfg.Storage.Enabled {
		store, err := storage.LoadStore(cfg.Storage.File)
		if err != nil {
			slog.Warn("gagal membuka pengaturan penyimpanan, memakai bawaan", "path", cfg.Storage.File, "err", err)
			store = storage.NewStore(cfg.Storage.File)
		}
		storageMgr = storage.New(storage.Config{
			Enabled: true, MountBase: cfg.Storage.MountBase, OwnerUser: cfg.Storage.OwnerUser, Umask: cfg.Storage.Umask,
			Poll: time.Duration(cfg.Storage.PollSeconds) * time.Second, ExtraExternal: cfg.Storage.ExtraExternal,
		}, store)
		if sharingMgr != nil {
			storageMgr.UsedBy = sharingMgr.UsingPath
		}
		go storageMgr.Watch(ctx)
	}

	// Wi-Fi management via NetworkManager's nmcli (Linux only). Absent nmcli is
	// normal (macOS, or a host not using NetworkManager): the feature simply
	// reports itself unavailable.
	var wifiClient *wifi.Client
	if runtime.GOOS == "linux" {
		if c, err := wifi.New(cfg.Wifi.Device); err == nil {
			wifiClient = c
		}
	}

	// Location gateway monitoring (opt-in, read-only) — docs/04-features.md §4.18.
	var gatewayMon *gateway.Monitor
	var forwarder *gateway.Forwarder
	if cfg.Gateway.Enabled {
		// Beside quick-links.yaml: a directory the service can already write to.
		var ferr error
		forwarder, ferr = gateway.NewForwarder(filepath.Join(filepath.Dir(cfg.Dashboard.QuickLinksFile), "gateway-forwards.yaml"), slog.Default())
		if ferr != nil {
			// Starting empty would overwrite the file on the next save.
			slog.Error("gateway: file penerus tidak terbaca, kontrol akses dimatikan", "err", ferr)
			forwarder = nil
		} else {
			go forwarder.Run(ctx)
		}
		targets := make([]gateway.Target, 0, len(cfg.Gateway.Central))
		for _, t := range cfg.Gateway.Central {
			targets = append(targets, gateway.Target{Label: t.Label, Addr: t.Addr})
		}
		gatewayMon = gateway.New(gateway.Config{Go2rtcURL: cfg.Gateway.Go2rtcURL, Central: targets, PollSeconds: cfg.Gateway.PollSeconds}, slog.Default())
		go gatewayMon.Run(ctx)
		go notify.NewGatewayMonitor(gatewayMon, notifySettings).Run(ctx, time.Duration(cfg.Gateway.PollSeconds)*time.Second)
	}

	// Same "non-critical, don't block startup" reasoning as quickLinks
	// above.
	folderShortcuts, err := foldershortcuts.Load(cfg.FolderShortcuts.SettingsFile)
	if err != nil {
		slog.Warn("gagal load folder shortcuts, mulai dengan daftar kosong", "path", cfg.FolderShortcuts.SettingsFile, "err", err)
		folderShortcuts = foldershortcuts.New(cfg.FolderShortcuts.SettingsFile)
	}

	deps := web.Deps{
		Sessions:                  sessions,
		Creds:                     creds,
		RateLimiter:               rateLimiter,
		Store:                     metricsStore,
		SSEInterval:               fastInterval,
		DockerEnabled:             cfg.Docker.Enabled,
		ProtectedUnits:            protectedUnits,
		Jail:                      jail,
		Jobs:                      jobQueue,
		MaxUploadSizeMB:           cfg.FileExplorer.MaxUploadSizeMB,
		Version:                   version,
		UpdateEnabled:             cfg.Update.Enabled,
		ConfigPath:                *configPath,
		CredentialsPath:           cfg.Auth.CredentialsFile,
		Listen:                    cfg.Server.Listen,
		SystemMonitoringSupported: systemMonitoringSupported,
		QuickLinks:                quickLinks,
		AppMeta:                   appMeta,
		Notify:                    notifySettings,
		FolderShortcuts:           folderShortcuts,
		BootLog:                   bootLedger,
		Wifi:                      wifiClient,
		Gateway:                   gatewayMon,
		Forwarder:                 forwarder,
		Sharing:                   sharingMgr,
		Storage:                   storageMgr,
		DiskAnalysisEnabled:       cfg.DiskAnalysis.Enabled,
	}
	if cfg.Docker.Enabled {
		dockerClient := docker.NewClient(cfg.Docker.SocketPath)
		dockerWatcher := docker.NewWatcher(dockerClient)
		go dockerWatcher.Run(ctx, time.Duration(cfg.Docker.WatchIntervalSec)*time.Second)
		deps.Docker = dockerClient
		deps.DockerWatcher = dockerWatcher
		deps.Lifecycle = docker.NewLifecycle(dockerClient, func() { dockerWatcher.RefreshNow(ctx) })
		if cfg.ContainerShell.Enabled {
			deps.ContainerShellEnabled = true
			deps.ContainerShellIdle = time.Duration(cfg.ContainerShell.IdleTimeoutMin) * time.Minute
			deps.ContainerShellMax = cfg.ContainerShell.MaxConcurrentSessions
			slog.Warn("shell container AKTIF — akun dashboard dapat menjalankan perintah di dalam container mana pun (setara root di host untuk container ber-docker.sock/host-mount)")
		}
		// Container-health alerts (crash loops, unhealthy, unexpected exits):
		// idle unless enabled in Settings > Notifications, so this costs one
		// settings read per tick by default.
		go notify.NewContainerMonitor(dockerClient, notifySettings).Run(ctx, 30*time.Second)
	}
	if cfg.Terminal.Enabled {
		deps.TerminalEnabled = true
		deps.TerminalManager = terminal.NewManager(
			cfg.Terminal.Shell,
			cfg.Terminal.MaxConcurrentSessions,
			time.Duration(cfg.Terminal.IdleTimeoutMin)*time.Minute,
		)
	}
	if cfg.DiskAnalysis.Enabled {
		deps.DiskAnalysisScanner = fileexplorer.NewDiskAnalysisScanner(
			jail,
			fileexplorer.ScanOptions{
				YieldEveryFiles: cfg.DiskAnalysis.ThrottleEveryFiles,
				YieldSleep:      time.Duration(cfg.DiskAnalysis.ThrottleSleepMs) * time.Millisecond,
			},
			time.Duration(cfg.DiskAnalysis.TimeoutSec)*time.Second,
		)
	}

	srv := web.NewServer(deps)

	httpServer := &http.Server{Addr: cfg.Server.Listen, Handler: srv.Handler()}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	slog.Info("taros starting", "version", version, "listen", cfg.Server.Listen)
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
	// Reached only via the signal path above (SIGTERM from systemd on a
	// normal stop/reboot/shutdown, or Ctrl-C): record it as deliberate. It
	// must happen here, synchronously — the process exits as soon as main
	// returns. A power cut, kill -9 or crash never gets here, which is the
	// whole point.
	if bootLedger != nil {
		bootLedger.MarkClean()
	}
}

// bootSources adapts the real machine (bootlog.OSSources) plus TarOS's own
// latest metrics to bootlog.Sources.
type bootSources struct {
	bootlog.OSSources
	metrics *store.Store
}

func (b bootSources) Metrics() (cpu, mem, cpuTemp float64, ok bool) {
	snap := b.metrics.Latest()
	if snap == nil {
		return 0, 0, 0, false
	}
	for _, t := range snap.Temps {
		if t.Celsius > cpuTemp {
			cpuTemp = t.Celsius
		}
	}
	return snap.CPU.TotalPercent, snap.Mem.UsedPercent, cpuTemp, true
}

func runSetup(args []string) {
	fs := flag.NewFlagSet("taros setup", flag.ExitOnError)
	configPath := fs.String("config", "./config.yaml", "path to config.yaml")
	_ = fs.Parse(args)

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "load config:", err)
		os.Exit(1)
	}

	// `taros setup` only ever bootstraps the *first* account now — TarOS
	// supports multiple accounts (see docs/10-roadmap.md), and letting
	// this overwrite an existing credentials.yaml would silently delete
	// every other account, not just reset "the" one admin like before.
	// Adding accounts after the first goes through Settings > Kelola
	// Pengguna instead (docs/04-features.md §4.7).
	if _, err := os.Stat(cfg.Auth.CredentialsFile); err == nil {
		fmt.Fprintln(os.Stderr, "credentials.yaml sudah ada di", cfg.Auth.CredentialsFile)
		fmt.Fprintln(os.Stderr, "untuk tambah akun baru, login lalu buka Settings > Kelola Pengguna.")
		fmt.Fprintln(os.Stderr, "untuk reset total, hapus file itu dulu lalu jalankan ulang perintah ini.")
		os.Exit(1)
	}

	reader := bufio.NewReader(os.Stdin)
	fmt.Print("Username admin: ")
	username, _ := reader.ReadString('\n')
	username = strings.TrimSpace(username)

	password, err := readPassword(reader, "Password: ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "read password:", err)
		os.Exit(1)
	}
	confirm, err := readPassword(reader, "Ulangi password: ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "read password:", err)
		os.Exit(1)
	}
	if password != confirm {
		fmt.Fprintln(os.Stderr, "password tidak sama")
		os.Exit(1)
	}
	if username == "" || password == "" {
		fmt.Fprintln(os.Stderr, "username/password tidak boleh kosong")
		os.Exit(1)
	}

	if err := auth.SaveCredentials(cfg.Auth.CredentialsFile, username, password); err != nil {
		fmt.Fprintln(os.Stderr, "save credentials:", err)
		os.Exit(1)
	}
	fmt.Println("Kredensial admin tersimpan di", cfg.Auth.CredentialsFile)
}

// readPassword hides input when run in an interactive terminal, and falls
// back to reading a line from the shared reader otherwise (piped input for
// scripted use — a fresh bufio.Reader here would drop already-buffered
// bytes read ahead by the caller's reader).
func readPassword(fallback *bufio.Reader, prompt string) (string, error) {
	fmt.Print(prompt)
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		return string(b), err
	}
	line, err := fallback.ReadString('\n')
	return strings.TrimSpace(line), err
}

// runSharingStatus prints what TarOS sees of file sharing on this machine
// (distro, Samba/FTP install state, exposure findings) as JSON, and changes
// nothing. Handy for bug reports: run it as root for the complete picture.
func runSharingStatus() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := json.MarshalIndent(sharing.NewDetector().Detect(ctx), "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "sharing-status:", err)
		os.Exit(1)
	}
	fmt.Println(string(out))
}

// runStorageStatus prints the external drives TarOS sees (read-only; it never
// mounts anything) — handy for checking a host before enabling auto-mount.
func runStorageStatus() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	def := config.Default().Storage
	m := storage.New(storage.Config{Enabled: def.Enabled, MountBase: def.MountBase, Umask: def.Umask}, storage.NewStore(""))
	out, err := json.MarshalIndent(m.Status(ctx), "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "storage-status:", err)
		os.Exit(1)
	}
	fmt.Println(string(out))
}

// runPasswd sets a new password for an existing account — the way back in when
// every password is forgotten (the web UI needs a login). It edits
// credentials.yaml directly; the running service keeps its accounts in memory,
// so it must be restarted to pick the change up (which also logs everybody out).
//
//	taros passwd [--config config.yaml] <username>
func runPasswd(args []string) {
	fs := flag.NewFlagSet("taros passwd", flag.ExitOnError)
	configPath := fs.String("config", "./config.yaml", "path to config.yaml")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "pemakaian: taros passwd [--config config.yaml] <username>")
		os.Exit(2)
	}
	username := fs.Arg(0)

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "load config:", err)
		os.Exit(1)
	}
	creds, err := auth.LoadCredentials(cfg.Auth.CredentialsFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "baca", cfg.Auth.CredentialsFile+":", err)
		os.Exit(1)
	}
	found := false
	for _, u := range creds.Usernames() {
		if u == username {
			found = true
		}
	}
	if !found {
		fmt.Fprintf(os.Stderr, "akun %q tidak ada. Akun yang ada: %s\n", username, strings.Join(creds.Usernames(), ", "))
		os.Exit(1)
	}

	reader := bufio.NewReader(os.Stdin)
	password, err := readPassword(reader, "Password baru untuk "+username+": ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "read password:", err)
		os.Exit(1)
	}
	confirm, err := readPassword(reader, "Ulangi password: ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "read password:", err)
		os.Exit(1)
	}
	if password != confirm {
		fmt.Fprintln(os.Stderr, "password tidak sama")
		os.Exit(1)
	}
	if err := creds.SetPassword(cfg.Auth.CredentialsFile, username, password); err != nil {
		switch {
		case errors.Is(err, auth.ErrPasswordTooShort):
			fmt.Fprintf(os.Stderr, "password minimal %d karakter\n", auth.MinPasswordLength)
		case errors.Is(err, auth.ErrPasswordTooLong):
			fmt.Fprintf(os.Stderr, "password maksimal %d byte\n", auth.MaxPasswordBytes)
		default:
			fmt.Fprintln(os.Stderr, "simpan password:", err)
		}
		os.Exit(1)
	}
	fmt.Println("Password", username, "diganti di", cfg.Auth.CredentialsFile)
	fmt.Println("Layanan yang sedang berjalan baru memakainya setelah di-restart (sekaligus mengeluarkan semua sesi):")
	fmt.Println("  sudo systemctl restart taros")
}
