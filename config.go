package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
)

type envSmtpFallback struct {
	Host        string
	Port        int
	Username    string
	Password    string
	FromAddress string
	FromName    string
	Security    string
}

func (e *envSmtpFallback) sender() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.FromAddress) != "" {
		return strings.TrimSpace(e.FromAddress)
	}
	return strings.TrimSpace(e.Username)
}

type config struct {
	listenAddr     string
	publicOrigin   string
	dbDSN          string
	idpOrigin      string
	idpClientID    string
	idpSecret      string
	photoLibOrigin string
	siteBaseURL    string
	encryptionKey  string
	bootstrapToken string
	concurrency    int
	sendInterval   time.Duration
	connectTimeout time.Duration
	readTimeout    time.Duration
	envFallback    *envSmtpFallback
	oss            ossConfig
}

func loadConfig(path string) (config, error) {
	values, err := readEnvFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return config{}, err
	}
	if values == nil {
		values = make(map[string]string)
	}
	for _, entry := range os.Environ() {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			values[k] = v
		}
	}
	return parseConfig(values)
}

func parseConfig(values map[string]string) (config, error) {
	listen := strings.TrimSpace(values["MAIL_LISTEN_ADDR"])
	if listen == "" {
		listen = "127.0.0.1:8092"
	}
	publicOrigin, err := normalizeOrigin(values["MAIL_PUBLIC_URL"], false)
	if err != nil {
		return config{}, fmt.Errorf("MAIL_PUBLIC_URL 配置无效：%w", err)
	}
	idpOrigin, err := normalizeOrigin(values["IDP_PUBLIC_URL"], false)
	if err != nil {
		return config{}, fmt.Errorf("IDP_PUBLIC_URL 配置无效：%w", err)
	}
	idpClientID := strings.TrimSpace(values["IDP_CLIENT_ID"])
	if idpClientID == "" {
		idpClientID = "photolib-mail"
	}
	idpSecret := trimQuotes(values["IDP_CLIENT_SECRET"])
	if len(idpSecret) < 16 || strings.ContainsAny(idpSecret, " \t\r\n") {
		return config{}, errors.New("IDP_CLIENT_SECRET 不能为空且不能包含空白字符")
	}

	var photoLibOrigin string
	if raw := strings.TrimSpace(values["PHOTOLIB_PUBLIC_URL"]); raw != "" {
		photoLibOrigin, err = normalizeOrigin(raw, false)
		if err != nil {
			return config{}, fmt.Errorf("PHOTOLIB_PUBLIC_URL 配置无效：%w", err)
		}
	}

	siteBaseURL := normalizeSiteURL(values["MAIL_SITE_BASE_URL"])
	if siteBaseURL == "" && photoLibOrigin != "" {
		siteBaseURL = photoLibOrigin + "/#/"
	}

	dbDSN, err := buildMySQLDSN(values)
	if err != nil {
		return config{}, err
	}

	concurrency := 2
	if raw := strings.TrimSpace(values["MAIL_CONCURRENCY"]); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 16 {
			return config{}, errors.New("MAIL_CONCURRENCY 必须是 1～16 之间的整数")
		}
		concurrency = n
	}

	sendInterval := time.Second
	if raw := strings.TrimSpace(values["MAIL_SEND_INTERVAL"]); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return config{}, errors.New("MAIL_SEND_INTERVAL 必须是合法的时间间隔，例如 1s 或 500ms")
		}
		sendInterval = d
	}

	connectTimeout := 10 * time.Second
	if raw := strings.TrimSpace(values["MAIL_CONNECT_TIMEOUT"]); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return config{}, errors.New("MAIL_CONNECT_TIMEOUT 必须是正的时间间隔")
		}
		connectTimeout = d
	}

	readTimeout := 30 * time.Second
	if raw := strings.TrimSpace(values["MAIL_READ_TIMEOUT"]); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return config{}, errors.New("MAIL_READ_TIMEOUT 必须是正的时间间隔")
		}
		readTimeout = d
	}

	bootstrapToken := trimQuotes(values["MAIL_BOOTSTRAP_TOKEN"])
	if bootstrapToken != "" && (len(bootstrapToken) < 24 || strings.ContainsAny(bootstrapToken, " \t\r\n")) {
		return config{}, errors.New("MAIL_BOOTSTRAP_TOKEN 长度至少 24 个字符且不能包含空白")
	}

	var fallback *envSmtpFallback
	smtpHost := strings.TrimSpace(values["SMTP_HOST"])
	smtpUser := strings.TrimSpace(values["SMTP_USERNAME"])
	smtpPass := trimQuotes(values["SMTP_PASSWORD"])
	if smtpHost != "" && smtpUser != "" && smtpPass != "" {
		port := 465
		if raw := strings.TrimSpace(values["SMTP_PORT"]); raw != "" {
			p, err := strconv.Atoi(raw)
			if err != nil || p < 1 || p > 65535 {
				return config{}, errors.New("SMTP_PORT 必须在 1～65535 之间")
			}
			port = p
		}
		sslEnabled := parseBoolDefault(values["SMTP_SSL"], true)
		starttls := parseBoolDefault(values["SMTP_STARTTLS"], false)
		sec := securityNone
		if sslEnabled {
			sec = securitySSL
		} else if starttls {
			sec = securitySTARTTLS
		}
		fallback = &envSmtpFallback{
			Host:        smtpHost,
			Port:        port,
			Username:    smtpUser,
			Password:    smtpPass,
			FromAddress: strings.TrimSpace(values["SMTP_FROM_ADDRESS"]),
			FromName:    strings.TrimSpace(values["SMTP_FROM_NAME"]),
			Security:    sec,
		}
	}

	var ossCfg ossConfig
	if bucket := strings.TrimSpace(values["OSS_BUCKET"]); bucket != "" {
		epRaw := strings.TrimSpace(values["OSS_ENDPOINT"])
		if epRaw == "" {
			epRaw = strings.TrimSpace(values["OSS_PRODUCTION_ENDPOINT"])
		}
		ep, err := parseOSSOrigin(epRaw)
		if err != nil {
			return config{}, fmt.Errorf("OSS_ENDPOINT 配置无效：%w", err)
		}
		pubEp, err := parseOSSOrigin(values["OSS_PUBLIC_ENDPOINT"])
		if err != nil {
			return config{}, fmt.Errorf("OSS_PUBLIC_ENDPOINT 配置无效：%w", err)
		}
		cdnDomain, err := parseOSSOrigin(values["OSS_CDN_DOMAIN"])
		if err != nil {
			return config{}, fmt.Errorf("OSS_CDN_DOMAIN 配置无效：%w", err)
		}
		cdnTTL := 1800 * time.Second
		if raw := strings.TrimSpace(values["OSS_CDN_AUTH_TTL"]); raw != "" {
			if secs, secErr := strconv.Atoi(raw); secErr == nil && secs > 0 {
				cdnTTL = time.Duration(secs) * time.Second
			} else if d, durErr := time.ParseDuration(raw); durErr == nil && d >= time.Second {
				cdnTTL = d
			} else {
				return config{}, errors.New("OSS_CDN_AUTH_TTL 必须是正秒数或时间间隔（例如 1800s）")
			}
		}
		maxFileMB := defaultMaxAttachmentMB
		if raw := strings.TrimSpace(values["OSS_MAX_FILE_SIZE_MB"]); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < minAttachmentMB || n > maxAttachmentMB {
				return config{}, fmt.Errorf("OSS_MAX_FILE_SIZE_MB 必须在 %d～%d 之间", minAttachmentMB, maxAttachmentMB)
			}
			maxFileMB = n
		}
		ossCfg = ossConfig{
			Bucket:           bucket,
			Region:           strings.TrimSpace(values["OSS_REGION"]),
			Endpoint:         ep,
			PublicEndpoint:   pubEp,
			AccessKeyID:      trimQuotes(values["OSS_ACCESS_KEY_ID"]),
			AccessKeySecret:  trimQuotes(values["OSS_ACCESS_KEY_SECRET"]),
			ECSRAMRole:       strings.TrimSpace(values["OSS_ECS_RAM_ROLE"]),
			CDNDomain:        cdnDomain,
			CDNAuthKey:       trimQuotes(values["OSS_CDN_AUTH_KEY"]),
			CDNAuthTTL:       cdnTTL,
			AttachmentPrefix: strings.TrimSpace(values["OSS_ATTACHMENT_PREFIX"]),
			DefaultMaxFileMB: maxFileMB,
		}
	}

	return config{
		listenAddr:     listen,
		publicOrigin:   publicOrigin,
		dbDSN:          dbDSN,
		idpOrigin:      idpOrigin,
		idpClientID:    idpClientID,
		idpSecret:      idpSecret,
		photoLibOrigin: photoLibOrigin,
		siteBaseURL:    siteBaseURL,
		encryptionKey:  trimQuotes(values["MAIL_ENCRYPTION_KEY"]),
		bootstrapToken: bootstrapToken,
		concurrency:    concurrency,
		sendInterval:   sendInterval,
		connectTimeout: connectTimeout,
		readTimeout:    readTimeout,
		envFallback:    fallback,
		oss:            ossCfg,
	}, nil
}

func buildMySQLDSN(values map[string]string) (string, error) {
	if raw := trimQuotes(values["MAIL_DB_DSN"]); raw != "" {
		return raw, nil
	}
	host := strings.TrimSpace(values["MAIL_DB_HOST"])
	name := strings.TrimSpace(values["MAIL_DB_NAME"])
	user := strings.TrimSpace(values["MAIL_DB_USER"])
	pass := trimQuotes(values["MAIL_DB_PASSWORD"])
	if host == "" && name == "" && user == "" {
		return "", nil
	}
	if host == "" {
		host = "127.0.0.1"
	}
	port := strings.TrimSpace(values["MAIL_DB_PORT"])
	if port == "" {
		port = "3306"
	}
	if name == "" || user == "" {
		return "", errors.New("MySQL 配置不完整：请提供 MAIL_DB_DSN 或同时填写 MAIL_DB_NAME 与 MAIL_DB_USER")
	}
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	cfg := mysqlDriver.NewConfig()
	cfg.User = user
	cfg.Passwd = pass
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(host, port)
	cfg.DBName = name
	cfg.ParseTime = true
	cfg.Loc = loc
	cfg.Collation = "utf8mb4_unicode_ci"
	cfg.Params = map[string]string{"charset": "utf8mb4"}
	if extra := strings.TrimSpace(values["MAIL_DB_PARAMS"]); extra != "" {
		if q, err := url.ParseQuery(extra); err == nil {
			for k, vals := range q {
				if len(vals) == 0 {
					continue
				}
				switch strings.ToLower(k) {
				case "parsetime":
					cfg.ParseTime = parseBoolDefault(vals[0], true)
				case "loc":
					if l, err := time.LoadLocation(vals[0]); err == nil {
						cfg.Loc = l
					}
				case "tls":
					cfg.TLSConfig = vals[0]
				default:
					cfg.Params[k] = vals[0]
				}
			}
		}
	}
	return cfg.FormatDSN(), nil
}

func normalizeOrigin(raw string, allowEmpty bool) (string, error) {
	v := trimQuotes(raw)
	if v == "" {
		if allowEmpty {
			return "", nil
		}
		return "", errors.New("不能为空")
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("必须是完整的 http(s) 源地址，例如 https://mail.example.com")
	}
	host := strings.ToLower(u.Host)
	if u.Scheme == "https" && u.Port() == "443" {
		host = strings.TrimSuffix(host, ":443")
	}
	if u.Scheme == "http" && u.Port() == "80" {
		host = strings.TrimSuffix(host, ":80")
	}
	return u.Scheme + "://" + host, nil
}

func normalizeSiteURL(raw string) string {
	v := trimQuotes(raw)
	if v == "" {
		return ""
	}
	if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
		v = "https://" + v
	}
	v = strings.TrimRight(v, "/")
	if strings.HasSuffix(v, "/#") {
		return v + "/"
	}
	if strings.Contains(v, "/#/") {
		return v
	}
	return v + "/#/"
}

func parseBoolDefault(raw string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return fallback
	}
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func trimQuotes(value string) string {
	v := strings.TrimSpace(value)
	if len(v) >= 2 && ((v[0] == '\'' && v[len(v)-1] == '\'') || (v[0] == '"' && v[len(v)-1] == '"')) {
		return v[1 : len(v)-1]
	}
	return v
}

func readEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	values := make(map[string]string)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		values[key] = trimQuotes(v)
	}
	return values, scanner.Err()
}
