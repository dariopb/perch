package main

import (
	"crypto/tls"
	"crypto/x509"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// The upstream exporter parses its environment before applying options and may
// log malformed values via OTel's global diagnostic logger. Validate first to
// prevent credentials in malformed endpoints/headers from reaching that logger.
func validateExporterEnvironment() error {
	fail := func() error { return safeError("perch-client: invalid OTLP environment configuration") }
	for _, prefix := range []string{"OTEL_EXPORTER_OTLP_", "OTEL_EXPORTER_OTLP_TRACES_"} {
		if value := os.Getenv(prefix + "ENDPOINT"); value != "" {
			u, err := url.Parse(value)
			if err != nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Fragment != "" {
				return fail()
			}
			if p := u.Port(); p != "" {
				n, err := strconv.Atoi(p)
				if err != nil || n < 1 || n > 65535 {
					return fail()
				}
			}
			query, err := url.ParseQuery(u.RawQuery)
			if err != nil {
				return fail()
			}
			// Authentication belongs in exporter headers, not URL query parameters.
			for key := range query {
				key = strings.ToLower(key)
				if strings.Contains(key, "token") || strings.Contains(key, "secret") || strings.Contains(key, "password") || key == "tkn" || key == "auth" || key == "key" || key == "api_key" || key == "apikey" {
					return fail()
				}
			}
		}
		if value := os.Getenv(prefix + "TIMEOUT"); value != "" {
			if n, err := strconv.Atoi(value); err != nil || n <= 0 {
				return fail()
			}
		}
		if value := os.Getenv(prefix + "HEADERS"); value != "" {
			for _, entry := range strings.Split(value, ",") {
				key, value, ok := strings.Cut(entry, "=")
				if !ok || !validHeaderKey(strings.TrimSpace(key)) {
					return fail()
				}
				decoded, err := url.PathUnescape(value)
				if err != nil || strings.ContainsAny(decoded, "\r\n\x00") {
					return fail()
				}
			}
		}
		if file := os.Getenv(prefix + "CERTIFICATE"); file != "" {
			data, err := os.ReadFile(file)
			if err != nil || !x509.NewCertPool().AppendCertsFromPEM(data) {
				return fail()
			}
		}
		cert, key := os.Getenv(prefix+"CLIENT_CERTIFICATE"), os.Getenv(prefix+"CLIENT_KEY")
		if (cert == "") != (key == "") {
			return fail()
		}
		if cert != "" {
			if _, err := tls.LoadX509KeyPair(cert, key); err != nil {
				return fail()
			}
		}
	}
	return nil
}

func validHeaderKey(key string) bool {
	if key == "" {
		return false
	}
	for _, c := range key {
		if c > 127 || !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", c)) {
			return false
		}
	}
	return true
}
