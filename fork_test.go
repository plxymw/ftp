package ftp

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// 这个文件覆盖本 fork 相对上游的 4 处改动。
// 原先这些改动一个测试都没有，其中 <DIR> 时间格式那条曾经因此长期损坏：
// 改动把两空格的格式"替换"成了一空格，上游 4 个真实用例全部解析失败，
// 而且从 2023 年一直没被发现。

// ── <DIR> 时间格式 ────────────────────────────────────────────

// 两种空格数必须各留一条格式串，不能合并。
// parseDirListLine 是按格式串长度切定长前缀再 Parse 的，
// 差一个字符整条就解析失败、该目录项被整个跳过。
func TestParseDirListLineSpaceVariants(t *testing.T) {
	for _, c := range []struct {
		name string
		line string
	}{
		{"两个空格（上游真实用例的格式）", "08-10-15  02:04PM       <DIR>          Billing"},
		{"一个空格（本 fork 增加的支持）", "08-10-15 02:04PM       <DIR>          Billing"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, err := parseDirListLine(c.line, time.Now(), time.UTC)
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			assert.Equal(t, "Billing", e.Name)
			assert.Equal(t, EntryTypeFolder, e.Type)
			assert.Equal(t, time.Date(2015, time.August, 10, 14, 4, 0, 0, time.UTC), e.Time)
		})
	}
}

// ── GBK 编码转换 ──────────────────────────────────────────────

func TestGbkRoundTrip(t *testing.T) {
	for _, s := range []string{"中文目录", "mixed 混合 name", "纯ASCII", ""} {
		gbk, err := utf8ToGbk([]byte(s))
		if err != nil {
			t.Fatalf("utf8ToGbk(%q) 出错: %v", s, err)
		}
		back, err := gbkToUtf8(gbk)
		if err != nil {
			t.Fatalf("gbkToUtf8 出错: %v", err)
		}
		assert.Equal(t, s, string(back), "往返转换必须还原")
	}
}

// 只有 DialWithDisabledUTF8(true) 时才做转换，否则原样透传——
// 转错了会让所有中文路径都失效
func TestToGbkOnlyWhenDisabled(t *testing.T) {
	const name = "中文目录"

	on := &ServerConn{}
	on.options = &dialOptions{disableUTF8: true}
	assert.NotEqual(t, name, on.toGbk(name), "启用时应转成 GBK")
	assert.Equal(t, name, on.toUtf8(on.toGbk(name)), "转回来应还原")

	off := &ServerConn{}
	off.options = &dialOptions{disableUTF8: false}
	assert.Equal(t, name, off.toGbk(name), "未启用时应原样透传")
	assert.Equal(t, name, off.toUtf8(name), "未启用时应原样透传")
}

// ── StorFromFile / 断点续传 ───────────────────────────────────

// 上游的 Stor 是阻塞式拷贝，拿不到底层连接。
// StorFromFile 返回 *Response，调用方自己控制写入节奏——
// shipfile 靠它做分块传输和超时控制。
func TestStorFromFile(t *testing.T) {
	mock, c := openConn(t, "127.0.0.1")

	r, err := c.StorFromFile("test", 0)
	if err != nil {
		t.Fatalf("StorFromFile 出错: %v", err)
	}
	if _, err := r.Write([]byte("storfile payload")); err != nil {
		t.Fatalf("写入出错: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("关闭出错: %v", err)
	}

	if err := c.Quit(); err != nil {
		t.Fatalf("Quit 出错: %v", err)
	}
	mock.Wait()
}

// offset 会先发 REST，用于断点续传
func TestStorFromFileWithOffset(t *testing.T) {
	mock, c := openConn(t, "127.0.0.1")

	r, err := c.StorFromFile("test", 5)
	if err != nil {
		t.Fatalf("带 offset 的 StorFromFile 出错: %v", err)
	}
	if _, err := r.Write([]byte("rest")); err != nil {
		t.Fatalf("写入出错: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("关闭出错: %v", err)
	}

	if err := c.Quit(); err != nil {
		t.Fatalf("Quit 出错: %v", err)
	}
	mock.Wait()
}

// ── Response 的读写超时 ───────────────────────────────────────

// 上游的 Response 没有超时接口，对端僵死时读写会永久阻塞。
// shipfile 依赖这两个方法给传输兜底。
func TestResponseDeadlines(t *testing.T) {
	mock, c := openConn(t, "127.0.0.1")

	// mock 的数据缓冲区在 STOR 时才建立，必须先写后读
	if err := c.Stor("test", strings.NewReader("deadline payload")); err != nil {
		t.Fatalf("Stor 出错: %v", err)
	}
	r, err := c.Retr("test")
	if err != nil {
		t.Fatalf("Retr 出错: %v", err)
	}

	if err := r.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SetReadDeadline 出错: %v", err)
	}
	if err := r.SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("SetWriteDeadline 出错: %v", err)
	}
	if _, err := io.ReadAll(r); err != nil {
		t.Fatalf("设置超时后读取应正常: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("关闭出错: %v", err)
	}

	if err := c.Quit(); err != nil {
		t.Fatalf("Quit 出错: %v", err)
	}
	mock.Wait()
}

// 已过期的读超时必须让读立即失败，而不是一直卡着
func TestResponseReadDeadlineExpires(t *testing.T) {
	mock, c := openConn(t, "127.0.0.1")

	if err := c.Stor("test", strings.NewReader("deadline payload")); err != nil {
		t.Fatalf("Stor 出错: %v", err)
	}
	r, err := c.Retr("test")
	if err != nil {
		t.Fatalf("Retr 出错: %v", err)
	}
	if err := r.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetReadDeadline 出错: %v", err)
	}
	if _, err := io.ReadAll(r); err == nil {
		t.Fatal("超时已过期，读取应当失败")
	}
	// 读超时后连接状态已不确定，这两个的错误不作断言
	_ = r.Close()
	_ = c.Quit()
	mock.Wait()
}
