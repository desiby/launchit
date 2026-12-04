// hello is a tiny demo app for launchit. It serves its identity, keeps a
// visit counter on a volume (if /data is mounted) and calls another
// service by internal DNS name when ?peer=host:port is given.
package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

var mu sync.Mutex

func counter() int {
	mu.Lock()
	defer mu.Unlock()
	if _, err := os.Stat("/data"); err != nil {
		return -1
	}
	b, _ := os.ReadFile("/data/visits")
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	n++
	os.WriteFile("/data/visits", []byte(strconv.Itoa(n)), 0o644)
	return n
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	host, _ := os.Hostname()
	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if peer := r.URL.Query().Get("peer"); peer != "" {
			c := &http.Client{Timeout: 3 * time.Second}
			resp, err := c.Get("http://" + peer + "/")
			if err != nil {
				http.Error(w, "peer error: "+err.Error(), 502)
				return
			}
			defer resp.Body.Close()
			io.WriteString(w, "via peer -> ")
			io.Copy(w, resp.Body)
			return
		}
		if name := r.URL.Query().Get("resolve"); name != "" {
			ips, err := net.LookupHost(name)
			fmt.Fprintf(w, "%s -> %v %v\n", name, ips, err)
			return
		}
		fmt.Fprintf(w, "hello from %s app=%s release=%s slot=%s node=%s message=%q visits=%d\n",
			host, os.Getenv("LAUNCHIT_APP"), os.Getenv("LAUNCHIT_RELEASE"), os.Getenv("LAUNCHIT_SLOT"),
			os.Getenv("LAUNCHIT_NODE"), os.Getenv("MESSAGE"), counter())
	})
	log.Printf("hello listening on :%s (release %s)", port, os.Getenv("LAUNCHIT_RELEASE"))
	if os.Getenv("CRASH") == "1" {
		log.Fatal("CRASH=1 set; exiting to simulate a bad release")
	}
	log.Fatal(http.ListenAndServe(":"+port, nil))
}
