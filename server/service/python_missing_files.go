package service

import (
	"bytes"
	"encoding/csv"
	"log"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// PythonPackageFilesMissing 判断一个包在对应版本的托管 venv 里是不是「pip 认为已安装、登记的文件却不在盘上」（#208）。
// 这种状态下普通的 pip install 只会输出 Requirement already satisfied，什么都不装，必须强制重装才修得好。
func PythonPackageFilesMissing(pythonVersion, name string) bool {
	canonicalName := CanonicalizePythonPackageName(name)
	sitePackages := findVenvSitePackages(ManagedPythonVenvDir(pythonVersion))
	if canonicalName == "" || sitePackages == "" {
		return false
	}
	_, _, missing := inspectPythonDists(sitePackages, canonicalName)
	return len(missing) > 0
}

// PythonForceReinstallTarget 给出强制重装这个包时该交给 pip 的写法（#208）；installed=false 表示托管 venv 里没装过它，
// 不需要强制，走普通安装即可。
// 要锁住当前版本：不带版本号的强制重装会升到最新版，批量重装就成了把所有包升级一遍，
// 再加上 --no-deps，还可能装出互相不兼容的版本。
func PythonForceReinstallTarget(pythonVersion, name string) (target string, installed bool) {
	canonicalName := CanonicalizePythonPackageName(name)
	sitePackages := findVenvSitePackages(ManagedPythonVenvDir(pythonVersion))
	if canonicalName == "" || sitePackages == "" {
		return name, false
	}
	all, complete, _ := inspectPythonDists(sitePackages, canonicalName)
	if len(all) == 0 {
		return name, false
	}
	// 用户自己写了版本约束或下载地址，以用户写的为准。
	if strings.ContainsAny(name, "=><~!@;") {
		return name, true
	}
	// 残留的旧版 dist-info 通常缺文件，所以先只看文件齐全的；一份齐全的都没有才看全部。
	candidates := complete
	if len(candidates) == 0 {
		candidates = all
	}
	version := func(requirement string) string { return requirement[strings.Index(requirement, "==")+2:] }
	for _, candidate := range candidates[1:] {
		// 有好几个版本，说不清哪个是当前的，不替用户猜。
		if version(candidate) != version(candidates[0]) {
			return name, true
		}
	}
	return candidates[0], true
}

// inspectPythonDists 查 site-packages 里各份 dist-info 的文件在不在，结果都写成 <名字>==<版本>（取自 dist-info 目录名）：
// all 是全部，complete 是文件齐全的，missing 是缺文件的。没有 RECORD 的判断不了，只进 all。
// canonicalName 非空时只看这一个包，为空时看全部。
// 同一个包留着几份 dist-info 时，只要有一份文件齐全就不进 missing：Magisk 开机用 cp -rf 回填快照，只覆盖不删，
// 升级过的包会残留旧版 dist-info。拿残留的旧版去判，会把好好的新版降级成旧版。
func inspectPythonDists(sitePackages, canonicalName string) (all, complete, missing []string) {
	intact := map[string]bool{} // 至少有一份 dist-info 文件齐全的包（规范名）
	distInfos, _ := filepath.Glob(filepath.Join(sitePackages, "*.dist-info"))
	for _, distInfo := range distInfos {
		// 名字里的 - 已被规范成 _，按最后一个 - 切。~ 开头的是 pip 中断留下的残目录，pip 自己也不认，跳过。
		base := strings.TrimSuffix(filepath.Base(distInfo), ".dist-info")
		i := strings.LastIndex(base, "-")
		if i <= 0 || strings.HasPrefix(base, "~") {
			continue
		}
		name := CanonicalizePythonPackageName(base[:i])
		if canonicalName != "" && name != canonicalName {
			continue
		}
		requirement := base[:i] + "==" + base[i+1:]
		all = append(all, requirement)
		// 没有 RECORD 就不知道该有哪些文件，按不缺处理。
		data, err := os.ReadFile(filepath.Join(distInfo, "RECORD"))
		if err != nil {
			continue
		}
		reader := csv.NewReader(bytes.NewReader(data))
		reader.FieldsPerRecord = -1
		rows, _ := reader.ReadAll()
		filesComplete := len(rows) > 0 // RECORD 是空的或解析不了，不能拿来证明文件齐全
		for _, row := range rows {
			file := row[0]
			// ../ 与绝对路径装在 site-packages 外面（命令行入口、man 手册）；字节码随时会被清掉再生成，都不算缺。
			if strings.HasPrefix(file, "../") || path.IsAbs(file) || filepath.IsAbs(file) ||
				strings.Contains("/"+file, "/__pycache__/") || strings.HasSuffix(file, ".pyc") {
				continue
			}
			// 只认「确实不存在」：读不了（权限、IO 错误）不等于丢了，不据此重装。
			if _, err := os.Stat(filepath.Join(sitePackages, filepath.FromSlash(file))); os.IsNotExist(err) {
				missing = append(missing, requirement)
				filesComplete = false
				break
			}
		}
		if filesComplete {
			complete = append(complete, requirement)
			intact[name] = true
		}
	}
	missing = slices.DeleteFunc(missing, func(requirement string) bool {
		return intact[CanonicalizePythonPackageName(requirement)]
	})
	return all, complete, missing
}

// repairPythonVenvMissingFiles 启动时把托管 venv 里缺文件的包按原版本强制重装（#208）。
// 看的是 venv 里全部的包，不只是面板登记过的：间接依赖缺了文件，脚本一样 import 失败。
// 不写标记、不改依赖记录的 status；没修好的下次启动会再被查出来重试。
func repairPythonVenvMissingFiles(version string) {
	sitePackages := findVenvSitePackages(ManagedPythonVenvDir(version))
	if sitePackages == "" {
		return
	}
	_, _, requirements := inspectPythonDists(sitePackages, "")
	if len(requirements) == 0 {
		return
	}
	log.Printf("[Python 依赖] Python %s 环境里有 %d 个包显示已安装、文件却不全：%s，后台按原版本重装", version, len(requirements), strings.Join(requirements, "、"))

	// 逐包执行而不是一条命令：pip 一条命令里任何一个包失败，整批都不装。
	failed := false
	for _, requirement := range requirements {
		var output bytes.Buffer
		cmd, err := newPythonLibcRepairCommandFunc(version, requirement)
		if err == nil {
			cmd.Stdout, cmd.Stderr = &output, &output
			err = runNodeABICommand(cmd, DependencyOperationTimeout())
		}
		if err != nil {
			failed = true
			log.Printf("warn: [Python 依赖] 按原版本重装 %s 失败（Python %s），下次启动会再试: %v；输出末尾：\n%s", requirement, version, err, tailNodeABIRebuildOutput(output.Bytes()))
		}
	}
	if !failed {
		log.Printf("[Python 依赖] Python %s 里文件不全的包已按原版本重装完成：%s", version, strings.Join(requirements, "、"))
	}
}
