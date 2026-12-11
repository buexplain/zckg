package zcmodel

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strconv"
	"strings"
)

type skeletonSlot struct {
	isGen  bool    // 是否为生成声明槽位（原位替换）
	hasGen bool    // 该槽位是否承载生成声明（混合 type 块承载块内生成类型时为 true）
	kind   genKind // isGen 为 true 时有效
	text   string  // 用户槽位：完整正文；生成槽位：仅保留的前置游离注释前缀
}

// generatedInsertions 计算缺失生成声明的落点：结构体补在配对方法前，方法补在配对结构体后。
// 无配对声明（如没有配对方法的 DO 结构体）追加到最后一个生成槽位之后（无生成槽位时置于首个用户槽位前）；
// 同一落点按 genKind 排序。
// beforeMap[i] 表示在 slots[i] 前插入，i == len(slots) 表示末尾。
func generatedInsertions(slots []skeletonSlot, carrierIdx map[genKind]int, genText map[genKind]string) map[int][]genKind {
	beforeMap := make(map[int][]genKind)
	var unpaired []genKind
	// 配对表必须覆盖全部生成声明种类：Entity 结构体 ↔ ToDO 互为配对；
	// DO 结构体没有配对方法（hasPair 为 false），缺失时恒走「无配对追加」。
	for _, pc := range []struct {
		self, partner genKind
		hasPair       bool
		after         bool
	}{
		{self: genEntType, partner: genToDO, hasPair: true},
		{self: genToDO, partner: genEntType, hasPair: true, after: true},
		{self: genDoType},
	} {
		if _, ok := carrierIdx[pc.self]; ok || genText[pc.self] == "" {
			continue
		}
		if pc.hasPair {
			if pidx, ok := carrierIdx[pc.partner]; ok {
				pos := pidx
				if pc.after {
					pos = pidx + 1
				}
				beforeMap[pos] = append(beforeMap[pos], pc.self)
				continue
			}
		}
		unpaired = append(unpaired, pc.self)
	}
	if len(unpaired) > 0 {
		base := 0
		for i, s := range slots {
			if s.hasGen {
				base = i + 1
			}
		}
		beforeMap[base] = append(beforeMap[base], unpaired...)
	}
	for pos := range beforeMap {
		kinds := beforeMap[pos]
		sort.Slice(kinds, func(i, j int) bool { return kinds[i] < kinds[j] })
	}
	return beforeMap
}

// writeOrReplaceStruct 将 Entity 和 DO 结构体（含关联方法）写入文件，采用「骨架保持式合并」。
//
// 骨架 = 原文件顶层的元素序列（原文件头、package 行、import、各顶层声明、文件尾注释）。
// 声明之间允许用显式分号分隔（如 `package p; var X = 1`、`type A struct{}; var X = 1`），
// 分号只是分隔符、不进入重建产物。
// 合并时骨架的排列结构原封不动——有哪些声明、按什么顺序、各自在什么位置都不变：
// 属于生成区的声明（Entity/DO 结构体、ToDO 方法）在各自原位替换为新内容，
// 用户声明（含其前置游离注释、同行尾注释、声明间游离注释与文件尾注释）的内容与顺序保留在原位置。
// 用户代码不产生位置漂移的噪音；但整个产物最终经 go/format 统一格式化（缩进、对齐、import 排序，
// 槽位间统一以一个空行分隔），因此首次再生成可能同时出现用户区的格式类变更。
//
// 生成声明按「逐声明独立槽位」识别与替换：Entity 结构体、ToDO、DO 结构体各占一个槽位，
// 即使它们之间夹着用户代码也不搬动。生成声明在原文件中缺失时（首次引入 DO、用户手删过 ToDO 等）
// 按配对落点补入：Entity 结构体↔ToDO 互为配对，结构体缺失补在其方法前、方法缺失补在其结构体后；
// DO 结构体没有配对方法，两个都缺或无配对时，追加到最后一个生成声明之后
// （原文件没有任何生成声明时置于首个用户声明之前）。
// 同一落点可能同时有配对插入与无配对追加，统一按标准顺序
// Entity 结构体 → ToDO → DO 结构体 排列，配对关系只决定插入位置。
// 当结构体位于同一个 type 块内时，槽位是整个块：方法缺失补在整个块之后、不会插入块内，
// 块内结构体把与其配对的方法钉在块后，因此当更靠前的生成声明也缺失时，完整标准顺序不保证
// （同一落点内插入的声明仍按上述标准顺序排列）。
// 同类生成声明出现多份时（如用户手写的值接收者 ToDO 与生成的指针接收者 ToDO 共存），
// 首个槽位原位替换、其余重复槽位移除，避免同名方法共存导致编译失败。
// DO 上的方法一律属用户代码：生成器不再产出 ToEntity，存量文件里遗留的 ToEntity 方法原位保留、不会被删除或替换。
//
// type 声明块按 Spec 粒度处理：块内生成 Spec 就地替换为新结构体、不再生成的生成 Spec 剔除，
// 重复生成的 Spec（含跨槽位重复）只保留首个、其余剔除，用户类型（含各自注释）与块内
// 不附着于任何 Spec 的游离注释原样保留；仅含一个生成 Spec 的声明以独立声明形态输出
// （不保留括号块），与首次生成的形态保持一致；但若存在块级 Doc 或生成 Spec 区间外的
// 其他注释（块内游离注释、`(`/`)` 同行注释等），则保留括号块，以免展开时丢失这些注释。
//
// go/parser 不会把 package 声明之前的 build tags/文件级注释放进 file.Decls，重建时按源码偏移
// 显式前置保留；已有文件的包名尊重原文件，仅新建文件使用目录推导包名（见 packageNameOf）。
// 最终产物统一经 go/format 格式化并原子写入，保留原文件权限位。
//
// neededImports 为生成代码引用的包及实际 selector 本地名（如 time.Time 需要路径 time、本地名 time），
// 写入时若文件缺少对应 import 会自动补上（合并进第一个保留的 import 块，避免形成两个 import 块）；
// 存量文件已用同名别名（如 time "time"）或默认导入绑定该本地名时视为已满足，不重复追加；
// 路径可推导默认包名而生成代码使用其他本地名时，补充显式别名导入（如 t "time"）；
// 路径末段无法推导包名时，按生成代码实际 selector 显式写别名（如 rand "math/rand/v2"）；
// 若同一本地名已绑定到另一路径，则返回冲突错误而不是写出重复绑定的不可编译文件。
// 反向地，旧生成代码引用过、而新生成代码与保留的用户代码都不再引用的 import spec 会被移除
// （如删去最后一个时间列后的 time），块内 spec 全部移除时整个 import 声明一并移除；
// _、. 导入、"C" 及包名无法由路径确定的 import 不做移除。
// filePath: 输出文件路径
// entityName: Entity 结构体名
// entityCode: Entity 结构体及 ToDO 方法的生成代码
// doName: DO 结构体名
// doCode: DO 结构体的生成代码
// neededImports: 生成代码需要导入的包及实际 selector 本地名
func writeOrReplaceStruct(filePath, entityName, entityCode, doName, doCode string, neededImports []neededImport) error {
	pkgName := packageNameOf(filePath)
	if err := validateNeededImportLocals(neededImports); err != nil {
		return err
	}

	// 文件不存在时直接创建，自动引入生成代码需要的 import
	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		return writeGeneratedFile(filePath, []byte(buildFileContent(pkgName, entityCode, doCode, neededImports)))
	}

	// 读取现有文件
	origContent, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}

	// 文件为空时按新建处理
	if strings.TrimSpace(string(origContent)) == "" {
		return writeGeneratedFile(filePath, []byte(buildFileContent(pkgName, entityCode, doCode, neededImports)))
	}

	// 把生成代码拆成三个声明（Entity 结构体、ToDO、DO 结构体），供逐声明原位替换。
	// 某段为空表示生成代码不含该声明（如调用方只传结构体）；此时该生成声明不写入，原文件中的旧槽位一并移除。
	entStructText, toDOMethodText, err := splitGeneratedCode(entityCode, entityName, "ToDO")
	if err != nil {
		return fmt.Errorf("生成代码存在语法错误: %v", err)
	}
	doStructText, _, err := splitGeneratedCode(doCode, doName, "")
	if err != nil {
		return fmt.Errorf("生成代码存在语法错误: %v", err)
	}
	genText := map[genKind]string{
		genEntType: entStructText,
		genToDO:    toDOMethodText,
		genDoType:  doStructText,
	}
	// genSpecText 为结构体的「Spec 形态」文本：去掉 type 关键字、保留 Doc 注释，
	// 用于把新结构体就地替换进 type (…) 块（块内 Spec 不带 type 关键字）。
	genSpecText := map[genKind]string{
		genEntType: structSpecText(entStructText, entityName),
		genDoType:  structSpecText(doStructText, doName),
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, origContent, parser.ParseComments)
	if err != nil {
		return fmt.Errorf("解析文件失败: %v", err)
	}
	tf := fset.File(file.Pos())
	off := func(p token.Pos) int { return tf.Offset(p) }

	// declStarts[i] 为第 i 个声明的起始偏移（含前置 Doc 注释）
	declStarts := make([]int, len(file.Decls))
	for i, decl := range file.Decls {
		declStarts[i] = off(decl.Pos())
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Doc != nil {
				declStarts[i] = off(d.Doc.Pos())
			}
		case *ast.FuncDecl:
			if d.Doc != nil {
				declStarts[i] = off(d.Doc.Pos())
			}
		}
	}
	// nextStart 返回第 i 个声明之后的下一个声明起点（无则为文件末尾），作为同行尾注释的扩展上限
	nextStart := func(i int) int {
		if i+1 < len(declStarts) {
			return declStarts[i+1]
		}
		return len(origContent)
	}
	// lineCommentEnd 若 end 之后同一行（仅隔空格/制表符/显式分号）紧跟注释组、且注释组起点早于 limit，
	// 返回该注释组的结束偏移，否则原样返回 end。用于把 `var X = 1 // c`、`func F() {} // c`、
	// `type A struct{}; // c` 这类位于声明 End() 之后的行尾注释并入声明区间。
	lineCommentEnd := func(end, limit int) int {
		for _, cg := range file.Comments {
			from := off(cg.Pos())
			if from < end {
				continue
			}
			if from >= limit || strings.TrimLeft(string(origContent[end:from]), " \t;") != "" {
				break
			}
			return off(cg.End())
		}
		return end
	}

	// skipDeclSeparators 跳过声明之间的空格、制表符与显式分号分隔符（如 `package p; var X = 1`、
	// `type A struct{}; var X = 1`），返回下一个声明或文件尾的偏移。分号只是语句分隔符，
	// 若留在骨架里会被拼到下一个声明之前，产出孤立的 ";" 而无法通过落盘前的语法自校验。
	skipDeclSeparators := func(pos int) int {
		for pos < len(origContent) {
			switch origContent[pos] {
			case ' ', '\t', ';':
				pos++
			default:
				return pos
			}
		}
		return pos
	}

	// 保留 package 声明之前的全部原文（build tags、文件级注释）与原 package 行（含同行尾注释）：
	// go/parser 不把它们放进 file.Decls，重建时必须显式前置，否则再生成会静默丢失。
	// 已有文件的包名尊重原文件，不强制改为输出目录推导的包名。
	pkgOffset := off(file.Package)
	pkgEnd := lineCommentEnd(off(file.Name.End()), nextStart(-1))
	fileHeader := origContent[:pkgOffset]
	pkgClause := origContent[pkgOffset:pkgEnd]

	if err := validateGeneratedTypeParams(file, entityName, doName); err != nil {
		return err
	}

	// specSpan 返回单个 Spec 的源码区间 [from, to)，包含其前置 Doc 注释与尾注释；
	// 无注释时退化为 Spec 自身的源码区间。
	specSpan := func(spec ast.Spec) (from, to int) {
		from = off(spec.Pos())
		to = off(spec.End())
		switch s := spec.(type) {
		case *ast.ImportSpec:
			if s.Doc != nil {
				from = off(s.Doc.Pos())
			}
			if s.Comment != nil {
				to = off(s.Comment.End())
			}
		case *ast.TypeSpec:
			if s.Doc != nil {
				from = off(s.Doc.Pos())
			}
			if s.Comment != nil {
				to = off(s.Comment.End())
			}
		}
		return from, to
	}

	// droppedBlockOrphanComments 返回整个 type 括号块被删除时应顺延的游离注释：
	// 仅处理真正的括号块；排除所有 Spec 自身的 Doc/尾注释区间，其余块内注释按源码顺序输出。
	// 空括号壳不保留；块级 Doc、`(`/`)` 同行注释与 Spec 之间的独立注释都视为游离内容。
	droppedBlockOrphanComments := func(d *ast.GenDecl, start, end int) string {
		if !d.Lparen.IsValid() {
			return ""
		}
		type commentSpan struct{ from, to int }
		var spans []commentSpan
		for _, cg := range file.Comments {
			from, to := off(cg.Pos()), off(cg.End())
			if from < start || to > end {
				continue
			}
			overlapsSpec := false
			for _, spec := range d.Specs {
				specFrom, specTo := specSpan(spec)
				if from < specTo && to > specFrom {
					overlapsSpec = true
					break
				}
			}
			if overlapsSpec {
				continue
			}
			spans = append(spans, commentSpan{from: from, to: to})
		}
		sort.Slice(spans, func(i, j int) bool { return spans[i].from < spans[j].from })
		var sb strings.Builder
		for _, span := range spans {
			sb.WriteString(strings.TrimSpace(string(origContent[span.from:span.to])))
			sb.WriteByte('\n')
		}
		return sb.String()
	}

	// lineSpan 把 [from, to) 扩展为整行区间（含行首缩进与行尾换行），仅当该区间独占若干整行时生效；
	// 与其他 spec 同行时连同其后的分号一并剔除（残留的 ; 会构成缺少路径的空 spec），否则原样返回；
	// 用于移除 import spec 时不留下空行或语法错误。
	lineSpan := func(from, to int) (int, int) {
		ls := from
		for ls > 0 && (origContent[ls-1] == ' ' || origContent[ls-1] == '\t') {
			ls--
		}
		le := to
		for le < len(origContent) && (origContent[le] == ' ' || origContent[le] == '\t' || origContent[le] == '\r') {
			le++
		}
		if (ls == 0 || origContent[ls-1] == '\n') && le < len(origContent) && origContent[le] == '\n' {
			return ls, le + 1
		}
		if le < len(origContent) && origContent[le] == ';' {
			le++
			for le < len(origContent) && (origContent[le] == ' ' || origContent[le] == '\t') {
				le++
			}
			return from, le
		}
		return from, to
	}

	// renderTypeBlock 在 type 声明块（区间 [start, end)）中就地替换生成的类型 Spec：
	// 每个生成 Spec 的「Doc 注释 + 声明 + 尾注释」区间整体换为新结构体文本
	// （新文本为空表示该生成声明不再生成，即剔除），用户类型 Spec、块级 Doc 注释、
	// 块内游离注释与其余原文原样保留。相比用 go/printer 重写过滤后的 AST，
	// 此法不重建声明节点，块内不附着于任何 Spec 的游离注释不会被丢弃。
	//
	// 生成 Spec 按 genKind 去重：alreadySeen 为进入本块前已出现过的种类（前序独立声明或
	// 前序块），本块内同种类也只输出首个；重复项就地剔除，避免同名类型共存。
	// 返回值 emitted 为本次实际写入的生成种类，供调用方更新 seenGen/carrierIdx。
	renderTypeBlock := func(d *ast.GenDecl, start, end int, alreadySeen map[genKind]bool) (string, map[genKind]bool) {
		var sb strings.Builder
		last := start
		emitted := make(map[genKind]bool)
		for _, spec := range d.Specs {
			k, ok := generatedTypeKind(spec, entityName, doName)
			if !ok {
				continue
			}
			from, to := specSpan(spec)
			sb.WriteString(string(origContent[last:from]))
			if genText[k] != "" && !alreadySeen[k] && !emitted[k] {
				sb.WriteString(genSpecText[k])
				emitted[k] = true
			}
			last = to
		}
		sb.WriteString(string(origContent[last:end]))
		return sb.String(), emitted
	}

	oldGenRefs, usedRefs, err := collectRegenerationRefs(file, entityName, entityCode, doName, doCode)
	if err != nil {
		return err
	}

	removedSpecs, droppedImportDecls := findUnusedGeneratedImports(file, neededImports, oldGenRefs, usedRefs)

	// 骨架保持式分类：以原文件顶层声明序列为骨架，逐个槽位（slot）收集，顺序即原顺序。
	// 生成声明槽位只保留其前置游离注释前缀，正文留到组装阶段用新内容替换；
	// 用户槽位保存完整正文（含前置游离注释、声明本体与同行尾注释），原位原样输出。
	// import 声明单独收集，统一前置到 package 行之后。
	type importEntry struct {
		decl       *ast.GenDecl
		lead       string // 前置游离注释
		start, end int    // 声明区间（含 Doc 与同行尾注释）
	}
	var imports []importEntry
	var slots []skeletonSlot
	carrierIdx := make(map[genKind]int) // 生成声明种类 → 承载它的槽位索引
	seenGen := make(map[genKind]bool)   // 已建立槽位的生成声明种类（重复出现时去重）
	existingImports := make(map[string]bool)
	// existingImportNames 记录现有 import spec 绑定的本地包名（含具名别名）。
	// 生成代码所需本地名来自字段类型 selector（如 time.Time 的 time、rand.Source 的 rand），
	// 同路径且绑定该本地名的默认导入或别名均视为满足；若该本地名已绑定到别的路径，
	// 继续追加导入会形成重复绑定，必须报错而不是写出坏文件。
	existingImportNames := make(map[string]string)

	prev := skipDeclSeparators(pkgEnd)
	pending := "" // 被移除声明之前的游离注释，顺延给下一个保留声明
	takeLead := func(lead string) string {
		s := strings.TrimLeft(pending+lead, " \t\r\n")
		pending = ""
		return s
	}

	for i, decl := range file.Decls {
		start := declStarts[i]
		end := lineCommentEnd(off(decl.End()), nextStart(i))
		lead := string(origContent[prev:start])
		prev = skipDeclSeparators(end)
		body := string(origContent[start:end])

		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				if droppedImportDecls[d] {
					pending += lead
					continue
				}
				imports = append(imports, importEntry{decl: d, lead: takeLead(lead), start: start, end: end})
				// 记录现有文件已导入的包路径与本地包名，供 neededImports 校验缺失时补充。
				// 无别名导入按路径直接标记为已存在；具名别名（如 mytime "time"）不满足
				// 生成代码所需的 time 本地名，仍会补充导入；同路径同本地名的别名
				// （如 time "time"、rand "math/rand/v2"）则由 existingImportNames 判定为已满足。
				for _, spec := range d.Specs {
					impSpec, ok := spec.(*ast.ImportSpec)
					if !ok || removedSpecs[spec] {
						continue
					}
					path, err := strconv.Unquote(impSpec.Path.Value)
					if err != nil {
						continue
					}
					if impSpec.Name == nil {
						existingImports[path] = true
					}
					if name := importLocalName(impSpec); name != "" {
						existingImportNames[name] = path
					}
				}
				continue
			}
			if d.Tok == token.TYPE {
				// 统计块内 Spec：有效的生成 Spec、用户 Spec、不再生成的生成 Spec
				genCount, userCount, dropCount := 0, 0, 0
				for _, spec := range d.Specs {
					if k, ok := generatedTypeKind(spec, entityName, doName); ok {
						if genText[k] == "" {
							dropCount++
						} else {
							genCount++
						}
					} else {
						userCount++
					}
				}
				switch {
				case genCount == 0 && dropCount == 0:
					// 纯用户 type 声明块：整块原位保留
					slots = append(slots, skeletonSlot{text: takeLead(lead) + body})
				case genCount == 0 && userCount == 0:
					// 块内仅含不再生成的生成类型：整块移除，块前与块内游离注释顺延
					pending += lead + droppedBlockOrphanComments(d, start, end)
				case genCount == 0:
					// 块内含用户类型，仅剔除不再生成的生成 Spec
					rendered, _ := renderTypeBlock(d, start, end, seenGen)
					slots = append(slots, skeletonSlot{text: takeLead(lead) + rendered})
				case len(d.Specs) == 1 && userCount == 0 && dropCount == 0:
					// 单一生成类型（标准的独立 type 声明，或仅含一个生成类型的括号块）：
					// 通常以独立声明形态就地替换，不保留括号块，与首次生成的形态一致。
					// 例外：块级 Doc 或生成 Spec 区间外的其他注释（块内游离注释、`(`/`)` 同行注释等）
					// 存在时保留括号块，否则展开会静默丢弃这些注释。
					k, _ := generatedTypeKind(d.Specs[0], entityName, doName)
					if seenGen[k] {
						pending += lead + droppedBlockOrphanComments(d, start, end)
						continue
					}
					specFrom, specTo := specSpan(d.Specs[0])
					// 仅括号块才需要保留块形态；独立 type 声明的 Doc 属于被替换的生成声明，
					// 按既有语义整体替换（旧 doc 丢弃），不能走 Spec 级替换。
					isBlock := d.Lparen.IsValid()
					keepBlock := isBlock && d.Doc != nil
					if isBlock && !keepBlock {
						for _, cg := range file.Comments {
							from, to := off(cg.Pos()), off(cg.End())
							if from < start || to > end {
								continue
							}
							if from >= specFrom && to <= specTo {
								continue // 生成 Spec 自身的 Doc/尾注释，随 Spec 替换
							}
							keepBlock = true
							break
						}
					}
					if keepBlock {
						// 只有一个生成 Spec，且 genText[k] 非空、seenGen[k] 为 false，
						// renderTypeBlock 必然写出该 Spec；保留块形态并原位替换。
						rendered, _ := renderTypeBlock(d, start, end, seenGen)
						slots = append(slots, skeletonSlot{hasGen: true, text: takeLead(lead) + rendered})
						seenGen[k] = true
						carrierIdx[k] = len(slots) - 1
						continue
					}
					seenGen[k] = true
					slots = append(slots, skeletonSlot{isGen: true, hasGen: true, kind: k, text: takeLead(lead)})
					carrierIdx[k] = len(slots) - 1
				default:
					// 混合 type 块（含用户类型，或含多个生成类型）：保留块形态，
					// 块内生成 Spec 就地替换、不再生成的生成 Spec 与重复生成的 Spec 剔除，
					// 用户 Spec 与游离注释原样保留
					rendered, emitted := renderTypeBlock(d, start, end, seenGen)
					if len(emitted) == 0 && userCount == 0 {
						// 块内生成 Spec 均为前序重复：整块移除，块前与块内游离注释顺延
						pending += lead + droppedBlockOrphanComments(d, start, end)
						continue
					}
					slots = append(slots, skeletonSlot{hasGen: len(emitted) > 0, text: takeLead(lead) + rendered})
					for k := range emitted {
						seenGen[k] = true
						carrierIdx[k] = len(slots) - 1
					}
				}
				continue
			}
			// 其他 GenDecl（var/const）：整块原位保留
			slots = append(slots, skeletonSlot{text: takeLead(lead) + body})
		case *ast.FuncDecl:
			if isGeneratedMethod(d, entityName) {
				k := genToDO
				// 生成代码不含该声明（genText[k] 为空）或该种类已有槽位时不再输出，避免重名方法共存
				if genText[k] == "" || seenGen[k] {
					pending += lead
					continue
				}
				seenGen[k] = true
				slots = append(slots, skeletonSlot{isGen: true, hasGen: true, kind: k, text: takeLead(lead)})
				carrierIdx[k] = len(slots) - 1
				continue
			}
			// 用户方法（含 Entity/DO 上的自定义方法，如手写的 ToEntity）：不再归位，原位保留
			slots = append(slots, skeletonSlot{text: takeLead(lead) + body})
		default:
			// 未知声明类型（防御性）：原样保留，避免任何用户代码丢失
			slots = append(slots, skeletonSlot{text: takeLead(lead) + body})
		}
	}
	// 文件尾：最后一个声明之后的注释，以及顺延到末尾仍未被认领的游离注释
	tail := strings.TrimSpace(pending + string(origContent[prev:]))

	missingImports, err := findMissingImports(neededImports, existingImports, existingImportNames)
	if err != nil {
		return err
	}
	// renderImport 输出保留的 import 声明：按源码偏移剔除 removedSpecs（连同所在整行），
	// 并把 missing 合并进来——已为 import (…) 块时在右括号前插入新 spec，其余原文（含注释）不变；
	// 单个 import "x" 时展开为 import (…) 块，保留原块 Doc 注释与各 spec 原文（含尾注释）。
	renderImport := func(e importEntry, missing []neededImport) string {
		d := e.decl
		var newLines strings.Builder
		for _, req := range missing {
			newLines.WriteString("\t")
			newLines.WriteString(formatNeededImport(req))
			newLines.WriteString("\n")
		}
		if !d.Lparen.IsValid() {
			if len(missing) == 0 {
				return string(origContent[e.start:e.end])
			}
			var sb strings.Builder
			tailFrom := off(d.End())
			for _, spec := range d.Specs {
				from, to := specSpan(spec)
				sb.WriteString("\t")
				sb.WriteString(string(origContent[from:to]))
				sb.WriteString("\n")
				if to > tailFrom {
					tailFrom = to
				}
			}
			if tailFrom > e.end {
				tailFrom = e.end
			}
			sb.WriteString(newLines.String())
			return string(origContent[e.start:off(d.Pos())]) + "import (\n" + sb.String() + ")" + string(origContent[tailFrom:e.end])
		}
		var sb strings.Builder
		last := e.start
		for _, spec := range d.Specs {
			if !removedSpecs[spec] {
				continue
			}
			from, to := lineSpan(specSpan(spec))
			sb.WriteString(string(origContent[last:from]))
			last = to
		}
		rparen := off(d.Rparen)
		sb.WriteString(string(origContent[last:rparen]))
		sb.WriteString(newLines.String())
		sb.WriteString(string(origContent[rparen:e.end]))
		return sb.String()
	}
	var importDecls []string
	for i, e := range imports {
		var missing []neededImport
		if i == 0 {
			missing = missingImports
		}
		importDecls = append(importDecls, e.lead+renderImport(e, missing))
	}
	if len(imports) == 0 && len(missingImports) > 0 {
		importDecls = append(importDecls, buildImportDecl(missingImports))
	}

	beforeMap := generatedInsertions(slots, carrierIdx, genText)

	// 按骨架顺序输出各槽位：生成声明槽位在原位替换为新内容，用户槽位原样，缺失的生成声明按落点插入。
	var out []string
	for i := 0; i <= len(slots); i++ {
		for _, k := range beforeMap[i] {
			out = append(out, genText[k])
		}
		if i == len(slots) {
			break
		}
		if s := slots[i]; s.isGen {
			out = append(out, s.text+genText[s.kind])
		} else {
			out = append(out, s.text)
		}
	}

	// 重建产物：原文件头 + 原 package 行 + imports + 骨架槽位（原序）+ 文件尾注释。
	// 存量文件 package 声明之前的原文（build tags、文件级注释）按原文前置保留，不做任何补写。
	var buf bytes.Buffer
	buf.Write(fileHeader)
	buf.Write(pkgClause)
	buf.WriteString("\n")

	for _, imp := range importDecls {
		buf.WriteString("\n")
		buf.WriteString(imp)
		buf.WriteString("\n")
	}

	buf.WriteString("\n")
	for i, s := range out {
		if i > 0 {
			buf.WriteString("\n\n")
		}
		buf.WriteString(s)
	}
	if tail != "" {
		if len(out) > 0 {
			buf.WriteString("\n\n")
		}
		buf.WriteString(tail)
	}
	buf.WriteString("\n")

	return writeGeneratedFile(filePath, buf.Bytes())
}
