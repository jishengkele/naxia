package db

import (
	"errors"
	"testing"
)

// builtinByName 取出内置模板定义，供用例直接驱动单条升级逻辑。
func builtinByName(t *testing.T, name string) builtinTaskTemplate {
	t.Helper()
	for _, b := range builtinTaskTemplates {
		if b.Name == name {
			return b
		}
	}
	t.Fatalf("内置模板 %q 不存在", name)
	return builtinTaskTemplate{}
}

// TestNewBuiltinTemplateSeedsUnderItsOwnName 盯住一个容易踩的坑：
// 后来版本**新增**一条内置模板时，老库上既没有它的正文指纹、也没有同名条目。
// upgradeBuiltinTemplate 之前把「没有指纹」一律当成「用户改过」，于是走
// seedNewerCopy 建出「<名字>（新版）」——运营者在模板列表里看到的是带后缀的
// 重复条目，而不是模板本身。
func TestNewBuiltinTemplateSeedsUnderItsOwnName(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	const name = "落地节点全链（存量优先）"
	b := builtinByName(t, name)
	suffixed := name + "（新版）"

	drop := func(n string) {
		t.Helper()
		if tpl, err := d.templateByName(n); err == nil && tpl != nil {
			if _, err := d.DeleteTaskTemplate(tpl.ID); err != nil {
				t.Fatalf("清理模板 %q: %v", n, err)
			}
		} else if err != nil && !errors.Is(err, ErrTaskTemplateNotFound) {
			t.Fatalf("查模板 %q: %v", n, err)
		}
	}
	drop(name)
	drop(suffixed)
	// 指纹缺失 = 老库升级的现场。
	if _, err := d.Exec(`DELETE FROM settings WHERE key = $1`, builtinTemplateDigestKey(name)); err != nil {
		t.Fatalf("清指纹: %v", err)
	}

	if err := d.upgradeBuiltinTemplate(b); err != nil {
		t.Fatalf("upgradeBuiltinTemplate: %v", err)
	}

	got, err := d.templateByName(name)
	if err != nil {
		t.Fatalf("新增的内置模板应以原名落库，实际查不到 %q: %v", name, err)
	}
	if got.Description != b.Description || got.Goal != b.Goal {
		t.Fatalf("落库内容与内置定义不一致（desc %d/%d 字节, goal %d/%d 字节）",
			len(got.Description), len(b.Description), len(got.Goal), len(b.Goal))
	}
	if _, err := d.templateByName(suffixed); err == nil {
		t.Fatalf("不应生成带「（新版）」后缀的重复模板 %q", suffixed)
	} else if !errors.Is(err, ErrTaskTemplateNotFound) {
		t.Fatalf("查 %q: %v", suffixed, err)
	}

	// 指纹要记下来，否则每次启动都会重新判定一遍。
	if v, ok, err := d.GetSetting(builtinTemplateDigestKey(name)); err != nil {
		t.Fatalf("读指纹: %v", err)
	} else if !ok || v == "" {
		t.Fatalf("指纹未记录（ok=%v value=%q）", ok, v)
	}

	// 再跑一次应当是幂等的：内容不变、不新增副本。
	if err := d.upgradeBuiltinTemplate(b); err != nil {
		t.Fatalf("二次 upgradeBuiltinTemplate: %v", err)
	}
	if tpl, err := d.templateByName(suffixed); err == nil && tpl != nil {
		t.Fatalf("二次执行生成了副本 %q", suffixed)
	}
}
