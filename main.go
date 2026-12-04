package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"simpledrive/internal/config"
	"simpledrive/internal/handler"
	"simpledrive/internal/syncclient"
	"simpledrive/internal/syncproto"

	"golang.org/x/crypto/bcrypt"
)

//go:embed web
var webFS embed.FS

const configFile = "config.json"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "setup":
			runSetup(os.Args[2:])
			return
		case "sync":
			runSync(os.Args[2:])
			return
		case "devices":
			runDevices(os.Args[2:])
			return
		case "version":
			fmt.Println(syncproto.BuildVersion())
			return
		}
	}

	// One 24MP decode alone needs ~150MB; a limit under that just makes the GC spin through it.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(256 << 20)
	}

	fs := flag.NewFlagSet("simpledrive", flag.ExitOnError)
	addr := fs.String("addr", "", "listen address as host:port, e.g. :8080 (overrides config)")
	fs.Parse(os.Args[1:])

	if *addr != "" {
		if err := config.ValidateAddr(*addr); err != nil {
			log.Fatalf("%v", err)
		}
	}

	cfg, err := config.Load(configFile)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if *addr != "" {
		cfg.Addr = *addr
	}

	srv := handler.New(cfg, webFS)
	log.Printf("simpledrive listening on %s, root=%s", cfg.Addr, cfg.RootDir)
	if err := http.ListenAndServe(cfg.Addr, srv); err != nil {
		log.Fatal(err)
	}
}

func runSetup(args []string) {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	username := fs.String("username", "", "login username (required)")
	password := fs.String("password", "", "plaintext password to hash (required)")
	rootDir := fs.String("root-dir", "", "directory to serve (required)")
	addr := fs.String("addr", "", "listen address as host:port, e.g. :8080 (required)")
	sessionHours := fs.Int("session-hours", 48, "session lifetime in hours")
	trashDays := fs.Int("trash-days", config.DefaultTrashDays, "days a deleted file stays in .trash; negative keeps it")
	fs.Parse(args)

	if *username == "" || *password == "" || *rootDir == "" || *addr == "" {
		if *username == "" {
			fmt.Fprintln(os.Stderr, "error: -username is required")
		}
		if *password == "" {
			fmt.Fprintln(os.Stderr, "error: -password is required")
		}
		if *rootDir == "" {
			fmt.Fprintln(os.Stderr, "error: -root-dir is required")
		}
		if *addr == "" {
			fmt.Fprintln(os.Stderr, "error: -addr is required")
		}
		fmt.Fprintln(os.Stderr, "usage: simpledrive setup -username <name> -password <password> -root-dir <path> -addr <addr> [options]")
		fs.PrintDefaults()
		os.Exit(1)
	}
	if err := config.ValidateAddr(*addr); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	if len(*password) < 12 {
		fmt.Fprintln(os.Stderr, "error: password must be at least 12 characters")
		os.Exit(1)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(*password), 12)
	if err != nil {
		log.Fatalf("bcrypt: %v", err)
	}

	cfg := config.Config{
		Addr:         *addr,
		RootDir:      *rootDir,
		Username:     *username,
		PasswordHash: string(hash),
		SessionHours: *sessionHours,
		TrashDays:    *trashDays,
	}

	data, _ := json.MarshalIndent(cfg, "", "  ")
	data = append(data, '\n')

	if err := os.WriteFile(configFile, data, 0600); err != nil {
		log.Fatalf("write %s: %v", configFile, err)
	}

	fmt.Printf("wrote %s\n", configFile)
}

// runSync is the desktop side: a background sync with a local web page to set it up and watch it.
func runSync(args []string) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(args) > 0 && args[0] == "init" {
		fs := flag.NewFlagSet("sync init", flag.ExitOnError)
		server := fs.String("server", "", "the drive's URL, e.g. https://drive.example.com (required)")
		dir := fs.String("dir", "", "local folder to keep in sync (required)")
		device := fs.String("device", "", "name for this device on the server (default: hostname)")
		username := fs.String("username", "", "login username (prompted when omitted)")
		fs.Parse(args[1:])
		if *server == "" || *dir == "" {
			fmt.Fprintln(os.Stderr, "usage: simpledrive sync init -server <url> -dir <path> [-device <name>]")
			fs.PrintDefaults()
			os.Exit(1)
		}
		if err := syncclient.Init(ctx, *server, *dir, *device, *username); err != nil {
			log.Fatal(err)
		}
		return
	}

	fs := flag.NewFlagSet("sync", flag.ExitOnError)
	once := fs.Bool("once", false, "sync once and exit, without the web page")
	noBrowser := fs.Bool("no-browser", false, "don't open the web page at start, once set up")
	uiAddr := fs.String("ui-addr", syncclient.DefaultUIAddr, "local address of the web page")
	interval := fs.Duration("interval", 5*time.Minute, "full rescan interval, a backstop for missed changes")
	foreground := fs.Bool("foreground", false, "stay attached to the terminal, logging to it")
	noUpdate := fs.Bool("no-update", false, "don't replace this binary with the server's when they differ")
	fs.Parse(args)

	var err error
	switch {
	case *once:
		err = syncclient.RunOnce(ctx)
	case !*foreground && !syncclient.InBackground():
		exe, ierr := syncclient.Install()
		if ierr != nil {
			log.Printf("couldn't copy to ~/.local/bin, so running from here: %v", ierr)
			exe, _ = os.Executable()
		}
		if err = syncclient.Background(exe, append([]string{"sync"}, args...)); err == nil {
			lp, _ := syncclient.LogPath()
			if self, _ := os.Executable(); ierr == nil && self != exe {
				fmt.Printf("Installed to %s; you can delete the file you ran.\n", exe)
			}
			fmt.Printf("SimpleDrive Sync is running in the background; its log is %s\n", lp)
		}
	default:
		err = syncclient.Serve(ctx, *uiAddr, !*noBrowser, !*noUpdate, *interval)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// runDevices lists or revokes the sync devices logged in to this server.
func runDevices(args []string) {
	fs := flag.NewFlagSet("devices", flag.ExitOnError)
	revoke := fs.String("revoke", "", "name of a device to log out")
	fs.Parse(args)

	cfg, err := config.Load(configFile)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if *revoke != "" {
		if err := handler.RevokeDevice(cfg, *revoke); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("revoked %s\n", *revoke)
		return
	}
	devs, err := handler.ListDevices(cfg)
	if err != nil {
		log.Fatal(err)
	}
	if len(devs) == 0 {
		fmt.Println("no sync devices")
		return
	}
	for _, d := range devs {
		fmt.Printf("%s\tadded %s\n", d.Name, d.Created.Local().Format("2006-01-02 15:04"))
	}
}
