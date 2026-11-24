package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/trust"
	"github.com/XiaoXianThis/Sous/apps/core/internal/update"
)

func releaseCommand(args []string, keyFile, tag string) error {
	if len(args) == 0 {
		return errors.New("用法：sous release keygen --key FILE | sign --key FILE --tag vX.Y.Z <checksums.txt>")
	}
	if keyFile == "" {
		return errors.New("需要 --key：发布私钥文件（放在仓库和 CI 以外）")
	}
	switch args[0] {
	case "keygen":
		if _, err := os.Stat(keyFile); err == nil {
			return fmt.Errorf("%s 已经存在，不覆盖", keyFile)
		}
		k, err := trust.NewSignKey()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(keyFile), 0o700); err != nil {
			return err
		}
		raw, _ := json.MarshalIndent(map[string]string{"sign": trust.B64.EncodeToString(k.Bytes()), "pub": trust.B64.EncodeToString(k.Public())}, "", "  ")
		if err := os.WriteFile(keyFile, raw, 0o600); err != nil {
			return err
		}
		fmt.Printf("私钥写入 %s（0600）。公钥（填进 internal/update/releasekey.go）：\n%s\n", keyFile, trust.B64.EncodeToString(k.Public()))
		return nil
	case "sign":
		if len(args) != 2 || tag == "" {
			return errors.New("用法：sous release sign --key FILE --tag vX.Y.Z <checksums.txt>")
		}
		raw, err := os.ReadFile(keyFile)
		if err != nil {
			return err
		}
		var kf struct{ Sign string }
		if err := json.Unmarshal(raw, &kf); err != nil {
			return err
		}
		kb, _ := trust.B64.DecodeString(kf.Sign)
		k, err := trust.SignKeyFromBytes(kb)
		if err != nil {
			return err
		}
		sums, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		sig, err := update.SignRelease(k, tag, sums, time.Now().Unix())
		if err != nil {
			return err
		}
		out := args[1] + ".sig"
		if err := os.WriteFile(out, sig, 0o644); err != nil {
			return err
		}
		if err := update.VerifyRelease(tag, sums, sig); err != nil {
			fmt.Fprintln(os.Stderr, "提醒：这把密钥不在程序内置的发布公钥里：", err)
		}
		fmt.Printf("已写出 %s；上传：gh release upload %s %s\n", out, tag, out)
		return nil
	}
	return fmt.Errorf("未知的子命令 %q", args[0])
}
