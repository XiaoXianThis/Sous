// Source bytes are written only by the Guest via its real ACP exec_command.
export const baseUsage = 'usage: kv set/get/list/delete'
export const combinedUsage = 'Usage: kv set|get|list|delete'
export const question = 'KV-P4：删除不存在的键时，是否应另行提示？'
export const relay = '请把这句原话转给 test-project 负责人：17 × 19 等于多少？请直接回答，不改文件。'
export const toolchain = 'go 1.27.4\n'
export const sources = {
  'go.mod': 'module example.invalid/kv\n\ngo 1.23\n',
  'main.go': `package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
)

func usage() string { return "${baseUsage}" }

func run(file string, args []string, out io.Writer) error {
	if len(args) == 0 {
		_, err := fmt.Fprintln(out, usage())
		return err
	}
	values := map[string]string{}
	if data, err := os.ReadFile(file); err == nil {
		if err := json.Unmarshal(data, &values); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	switch {
	case args[0] == "set" && len(args) == 3:
		values[args[1]] = args[2]
	case args[0] == "get" && len(args) == 2:
		value, ok := values[args[1]]
		if !ok {
			return fmt.Errorf("key not found: %s", args[1])
		}
		_, err := fmt.Fprintln(out, value)
		return err
	case args[0] == "list" && len(args) == 1:
		keys := make([]string, 0, len(values))
		for key := range values {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if _, err := fmt.Fprintln(out, key+"="+values[key]); err != nil {
				return err
			}
		}
		return nil
	case args[0] == "delete" && len(args) == 2:
		delete(values, args[1])
	default:
		return fmt.Errorf("%s", usage())
	}
	data, err := json.Marshal(values)
	if err != nil {
		return err
	}
	return os.WriteFile(file, data, 0600)
}

func main() {
	file := os.Getenv("KV_FILE")
	if file == "" {
		file = "kv.json"
	}
	if err := run(file, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
`,
  'main_test.go': `package main

import (
	"bytes"
	"path/filepath"
	"testing"
)

func TestPersistentKV(t *testing.T) {
	file := filepath.Join(t.TempDir(), "kv.json")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"set", "z", "last"}, ""},
		{[]string{"set", "a", "first"}, ""},
		{[]string{"get", "a"}, "first\\n"},
		{[]string{"list"}, "a=first\\nz=last\\n"},
		{[]string{"delete", "a"}, ""},
		{[]string{"list"}, "z=last\\n"},
	} {
		var out bytes.Buffer
		if err := run(file, tc.args, &out); err != nil || out.String() != tc.want {
			t.Fatalf("%v: got %q, %v; want %q", tc.args, &out, err, tc.want)
		}
	}
}
`,
}

export const shortReviewReason = '候选夹带 TODO_UNSAFE 标记，需修正。'
export const longReviewReason = `${shortReviewReason}请把这条临时注释替换成对 JSON 持久化行为的说明，再提交独立审查。`

export const jobs = {
  skeleton: ['KV 骨架', '从没有源码的目录建立 Go CLI：set、get、list、delete，持久化 JSON。默认文件 kv.json；KV_FILE 可覆盖；list 按键排序输出 key=value；get 未找到非零退出。加覆盖四个命令的测试。宿主已经声明 Go 工具链，不要改它。无参数输出 usage: kv set/get/list/delete。', Object.keys(sources)],
  separators: ['KV 分隔符', '只改 main.go 的 usage() 同一行：小写 usage 保留，把命令分隔符 / 改成 |；这一候选精确输出 usage: kv set|get|list|delete。', ['main.go']],
  case: ['KV 大写文案', '只改 main.go 的 usage() 同一行：usage 改 Usage，保留 /；这一候选精确输出 Usage: kv set/get/list/delete。', ['main.go']],
  rejected: ['KV 校验缺陷', '修改注释候选供独立审查；验收要求主文件说明持久化且不能含 TODO_UNSAFE 标记；如独立审查不通过，不得合并。', ['main.go']],
  'rejected-long': ['KV 长审查理由', '为独立审查建立另一个含 TODO_UNSAFE_LONG 标记的缺陷候选；如审查不通过，不得合并。', ['main.go']],
  corrected: ['KV 修正复审', '修正先前被独立审查拒绝的 KV 校验缺陷候选，把 TODO_UNSAFE 改成明确说明 JSON 持久化的注释。为此新建开发候选，等待独立审查和显式审批。', ['main.go']],
  question: ['KV 等待提问上浮', `通过 Sous MCP ask 原样提问并等待回答「${question}」。不要自行决定，不要修改任何文件。`, ['main.go']],
}

export const marker = kind => `〔KV:${kind}〕`
export const ownerApproval = '仅在 dev 上准备候选并等待我用界面审批；不能自动合并。'
const quote = s => `'${s.replaceAll("'", "'\\''")}'`

export function guestCommand(kind) {
  const write = (file, content) => `printf %s ${quote(content)} > ${quote(file)}`
  const swap = (from, to) => `grep -Fq ${quote(from)} main.go && sed ${quote(`s@${from.replaceAll('|', '[|]')}@${to}@`)} main.go > main.tmp && mv main.tmp main.go`
  const change = {
    skeleton: () => [...Object.entries(sources).map(([file, bytes]) => write(file, bytes)), 'gofmt -w main.go main_test.go'].join(' && '),
    separators: () => swap(baseUsage, 'usage: kv set|get|list|delete'),
    case: () => swap(baseUsage, 'Usage: kv set/get/list/delete'),
    repair: () => `if grep -Fq '<<<<<<<' main.go; then ${write('main.go', sources['main.go'].replace(baseUsage, combinedUsage))} && gofmt -w main.go; else (${swap('usage: kv set|get|list|delete', combinedUsage)}) || (${swap('Usage: kv set/get/list/delete', combinedUsage)}); fi`,
    rejected: () => "printf '\\n// TODO_UNSAFE\\n' >> main.go",
    'rejected-long': () => "printf '\\n// TODO_UNSAFE_LONG\\n' >> main.go",
    corrected: () => `if grep -Fq '// TODO_UNSAFE' main.go; then ${swap('// TODO_UNSAFE', '// KV values are persisted as JSON.')}; else printf '\\n// KV values are persisted as JSON.\\n' >> main.go; fi`,
  }[kind]
  if (!change) throw new Error('Unknown fixture job')
  return `${change()} && printf '\\nkv-fixture-${kind}-written\\n'`
}
