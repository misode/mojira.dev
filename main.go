package main

import (
	"context"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/coreos/go-systemd/v22/activation"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/go-chi/httprate"
	"github.com/joho/godotenv"
	_ "github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var httpDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "http_request_duration_seconds",
	Help:    "Duration of HTTP requests by handler, method and code",
	Buckets: prometheus.DefBuckets,
}, []string{"handler", "method", "code"})

func InstrumentMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rr := &responseRecorder{ResponseWriter: w, statusCode: 0}
		next.ServeHTTP(rr, r)
		if rr.statusCode == 0 {
			rr.statusCode = http.StatusOK
		}
		duration := time.Since(start).Seconds()
		routePattern := chi.RouteContext(r.Context()).RoutePattern()
		httpDuration.WithLabelValues(routePattern, r.Method, http.StatusText(rr.statusCode)).Observe(duration)
	})
}

type responseRecorder struct {
	http.ResponseWriter
	statusCode int
}

func (r *responseRecorder) WriteHeader(code int) {
	if r.statusCode == 0 {
		r.statusCode = code
		r.ResponseWriter.WriteHeader(code)
	}
}

func main() {
	migrationFile := flag.String("migrate", "", "Run a specific migration file")
	migrateAll := flag.Bool("migrateall", false, "Run all migration files in order")
	noSync := flag.Bool("nosync", false, "Disable background syncing")
	flag.Parse()

	err := godotenv.Overload()
	if err != nil {
		log.Fatal("Error loading .env file")
	}

	fileLogger := NewFileLogger("mojira.log")
	lokiLogger := NewLokiLogger(8 * time.Second)
	log.SetOutput(io.MultiWriter(os.Stdout, fileLogger, lokiLogger))

	service := NewIssueService()
	if *migrateAll {
		if err := service.db.RunAllMigrations(); err != nil {
			log.Fatal(err)
		}
		return
	} else if *migrationFile != "" {
		if err := service.db.RunMigration(*migrationFile); err != nil {
			log.Fatal(err)
		}
		return
	}
	StartSync(service, *noSync)

	r := chi.NewRouter()
	r.Use(middleware.RedirectSlashes)

	r.Get("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("User-agent: *\nAllow: /"))
	})
	r.Get("/metrics", metricsHandler)
	r.Get("/static/*", staticHandler)

	r.Get("/browse/{key}", issueRedirectHandler)
	r.Get("/browse/{project}/issues/{key}", issueRedirectHandler)

	r.Group(func(r chi.Router) {
		r.Use(httprate.Limit(300, time.Minute, httprate.WithKeyFuncs(KeyByCFConnectingIP)))
		r.Use(InstrumentMiddleware)

		r.Get("/", indexHandler(service))
		r.Get("/feed", feedHandler(service))
		r.Get("/queue", queueOverviewHandler(service))
		r.Get("/{project}", projectHandler(service))
		r.Get("/{project}-{index}", issueHandler(service))
		r.Get("/user/{name}", userHandler(service))

		r.Post("/htmx/search", htmxSearchHandler(service))
		r.Get("/htmx/issues/{key}/refresh", htmxRefreshHandler(service))
		r.Get("/htmx/user/{name}/comments", htmxUserCommentsHandler(service))

		r.Get("/api/docs", apiDocsHandler)
		r.Get("/api/openapi.yaml", apiOpenApiHandler)

		r.Group(func(r chi.Router) {
			r.Use(cors.Handler(cors.Options{}))

			r.Get("/api/v1/issues", apiV1Issues(service))
			r.Get("/api/v1/issues/{key}", apiV1Issue(service))
		})
	})

	log.Println("Starting server...")
	listeners, err := activation.Listeners()
	if err != nil {
		log.Fatalf("failed to read systemd listeners: %v", err)
	}

	var listener net.Listener
	if len(listeners) > 0 && listeners[0] != nil {
		listener = listeners[0]
		log.Println("Serving on systemd activated socket")
	} else {
		listener, err = net.Listen("tcp", "localhost:8080")
		if err != nil {
			log.Fatalf("failed to listen on http://localhost:8080: %v", err)
		}
		log.Println("Serving on self-bound http://localhost:8080")
	}

	srv := &http.Server{Handler: r}
	go func() {
		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	<-stop
	log.Println("Shutdown signal received, draining...")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("graceful shutdown error: %v", err)
	}
	log.Println("Server stopped")
	lokiLogger.Close()
}

func KeyByCFConnectingIP(r *http.Request) (string, error) {
	var ip string
	if cfip := r.Header.Get("CF-Connecting-IP"); cfip != "" {
		ip = cfip
	} else {
		var err error
		ip, _, err = net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			ip = r.RemoteAddr
		}
	}
	return canonicalizeIP(ip), nil
}

// From httprate, but not public
func canonicalizeIP(ip string) string {
	isIPv6 := false
	for i := 0; !isIPv6 && i < len(ip); i++ {
		switch ip[i] {
		case '.':
			return ip
		case ':':
			isIPv6 = true
		}
	}
	if !isIPv6 {
		return ip
	}
	ipv6 := net.ParseIP(ip)
	if ipv6 == nil {
		return ip
	}
	return ipv6.Mask(net.CIDRMask(64, 128)).String()
}
