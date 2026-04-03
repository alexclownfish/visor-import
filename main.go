package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

type MaintVMRow struct {
	ID          string
	VMName      string
	VMOpenID    string
	VMOpenState string
	ControlIP   string
}

type LoginPayload struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type LoginResp struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		Token string `json:"token"`
	} `json:"data"`
}

type HostCreatePayload struct {
	Type        string   `json:"type"`
	OsType      string   `json:"osType"`
	Name        string   `json:"name"`
	Code        string   `json:"code"`
	Address     string   `json:"address"`
	Port        int      `json:"port"`
	GroupIdList []int    `json:"groupIdList"`
	Tags        []string `json:"tags"`
	Description string   `json:"description"`
}

func md5Encrypt(text string) string {
	sum := md5.Sum([]byte(text))
	return hex.EncodeToString(sum[:])
}

func promptLine(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && !strings.Contains(err.Error(), "EOF") {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func doPostJSON(client *http.Client, url string, headers map[string]string, payload any) ([]byte, int, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal payload: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, 0, fmt.Errorf("new request: %w", err)
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return body, resp.StatusCode, fmt.Errorf("http status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, resp.StatusCode, nil
}

func getMySQLData(mysqlHost, mysqlUser, mysqlPassword string, mysqlPort int, dbName string) ([]MaintVMRow, error) {
	dsn := fmt.Sprintf(
		"%s:%s@tcp(%s:%d)/%s?charset=utf8mb4&parseTime=True&loc=Local",
		mysqlUser,
		mysqlPassword,
		mysqlHost,
		mysqlPort,
		dbName,
	)

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	defer db.Close()

	ctx, cancel := contextWithTimeout(30 * time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("ping mysql: %w", err)
	}

	// 与 Python 版本保持一致：先执行一次 SHOW TABLES（结果不使用）
	if _, err := db.ExecContext(ctx, "SHOW TABLES"); err != nil {
		return nil, fmt.Errorf("show tables: %w", err)
	}

	query := "SELECT id,vm_name,vm_open_id,vm_open_state,control_ip FROM `maint_vm` WHERE `del_flag` = '0'"
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("query maint_vm: %w", err)
	}
	defer rows.Close()

	var out []MaintVMRow
	for rows.Next() {
		var id, vmName, vmOpenID, vmOpenState, controlIP sql.RawBytes
		if err := rows.Scan(&id, &vmName, &vmOpenID, &vmOpenState, &controlIP); err != nil {
			return nil, fmt.Errorf("scan row: %w", err)
		}
		out = append(out, MaintVMRow{
			ID:          strings.TrimSpace(string(id)),
			VMName:      strings.TrimSpace(string(vmName)),
			VMOpenID:    strings.TrimSpace(string(vmOpenID)),
			VMOpenState: strings.TrimSpace(string(vmOpenState)),
			ControlIP:   strings.TrimSpace(string(controlIP)),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows err: %w", err)
	}
	return out, nil
}

// 小工具：避免每个函数都重复写 context.WithTimeout
func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func createHost(client *http.Client, baseURL, token string, row MaintVMRow) error {
	url := baseURL + "/orion-visor/api/asset/host/create"
	headers := map[string]string{
		"Authorization": "Bearer " + token,
		"Content-Type":  "application/json",
	}
	payload := HostCreatePayload{
		Type:        "SSH",
		OsType:      "LINUX",
		Name:        row.VMName,
		Code:        row.VMOpenID, // 与 Python：str(vm_open_id)
		Address:     row.ControlIP,
		Port:        22,
		GroupIdList: []int{2},
		Tags:        []string{},
		Description: "",
	}

	fmt.Printf("payload: %+v\n", payload)
	body, _, err := doPostJSON(client, url, headers, payload)
	if err != nil {
		return fmt.Errorf("post host create: %w", err)
	}

	var resp any
	if err := json.Unmarshal(body, &resp); err != nil {
		fmt.Printf("响应不是有效 JSON：%s\n", strings.TrimSpace(string(body)))
		return nil
	}
	fmt.Printf("响应数据：%v\n", resp)
	return nil
}

func main() {
	var (
		ip       = flag.String("ip", "localhost", "orion-visor IP")
		port     = flag.Int("port", 9200, "orion-visor port")
		username = flag.String("username", "admin", "login username")

		loginPwdMode = flag.String(
			"login-pwd-mode",
			"md5-lower",
			"login password mode: md5-lower|md5-upper|raw",
		)

		mysqlHost = flag.String("mysql-host", "mysql.smp", "MySQL host")
		mysqlUser = flag.String("mysql-user", "root", "MySQL username")
		mysqlPort = flag.Int("mysql-port", 3306, "MySQL port")
		mysqlDB   = flag.String("mysql-db", "sama_pool", "MySQL database")
	)
	flag.Parse()

	userPassword, err := promptLine("user password:")
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取用户密码失败: %v\n", err)
		return
	}
	mysqlPassword, err := promptLine("mysql password:")
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取数据库密码失败: %v\n", err)
		return
	}

	// orion-visor 侧对 login payload 的 password 加密规则可能不同，这里做成可切换模式便于排查。
	var encryptedPwd string
	switch *loginPwdMode {
	case "raw":
		encryptedPwd = userPassword
	case "md5-upper":
		encryptedPwd = strings.ToUpper(md5Encrypt(userPassword))
	case "md5-lower":
		fallthrough
	default:
		encryptedPwd = md5Encrypt(userPassword)
	}
	fmt.Println(encryptedPwd)

	baseURL := fmt.Sprintf("http://%s:%d", *ip, *port)
	loginURL := baseURL + "/orion-visor/api/infra/auth/login"

	client := &http.Client{Timeout: 30 * time.Second}

	loginPayload := LoginPayload{
		Username: *username,
		Password: encryptedPwd,
	}

	var loginHeaders = map[string]string{
		"Content-Type": "application/json",
	}

	body, _, err := doPostJSON(client, loginURL, loginHeaders, loginPayload)
	if err != nil {
		fmt.Fprintf(os.Stderr, "请求失败: %v\n", err)
		return
	}

	var loginResp LoginResp
	if err := json.Unmarshal(body, &loginResp); err != nil {
		fmt.Fprintf(os.Stderr, "解析登录响应失败: %v\n", err)
		return
	}

	if loginResp.Code != 200 {
		fmt.Printf("登录失败: %s\n", loginResp.Msg)
		return
	}

	token := loginResp.Data.Token
	fmt.Printf("登录成功: %s\n", loginResp.Msg)
	fmt.Printf("Token: %s\n", token)

	data, err := getMySQLData(*mysqlHost, *mysqlUser, mysqlPassword, *mysqlPort, *mysqlDB)
	if err != nil {
		fmt.Fprintf(os.Stderr, "获取 MySQL 数据失败: %v\n", err)
		return
	}
	fmt.Println(data)

	if data != nil {
		for _, row := range data {
			if err := createHost(client, baseURL, token, row); err != nil {
				fmt.Printf("创建主机失败 (row=%s): %v\n", row.ID, err)
			}
		}
	}
}
