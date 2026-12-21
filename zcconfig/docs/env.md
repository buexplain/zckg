# Env 通道：`.env` 装载与泛型读取

适用范围：`LoadEnv`、`Env`、`EnvAll` 的对外契约与实现原理。转换细节见 [cast.md](cast.md)，错误模型见 [errors.md](errors.md)。

## 数据模型

```text
envData map[string]string   // 值 = .env 解析后的文本（去引号、处理转义、移除行尾注释、展开变量），零类型推断
envMu   sync.RWMutex        // LoadEnv 写 Lock；Env / EnvAll 读 RLock
```

- 存储值**恒为 string**，因此 `Env` 的 `*TypeMismatchError.Actual` 恒为 `string`，nil 分支对 Env 不可达。
- 不缓存 OS 环境变量：每次 `Env` 未命中 `envData` 时才调用 `os.LookupEnv`。
- 存储的是**解析后文本**而非原始文件字节：`EnvAll` 看到的是去掉引号、处理转义、移除行尾注释并展开变量后的结果。

## 装载：`LoadEnv(path)`

```mermaid
flowchart TD
    A[os.ReadFile path] -->|失败| E1[error: 打开 .env 文件失败 + 路径]
    A --> B[剥离首行首个非空白位置的 UTF-8 BOM]
    B --> C[解析器：换行归一、语句切分、引号/注释/转义/变量展开]
    C -->|语法错误| E2[error: 解析 .env 文件失败 + 路径 + 脱敏原因]
    C --> D[校验全部 key：非空、仅 Unicode 字母/数字/_/.]
    D -->|非法 key| E3[error: 解析 .env 文件失败 + 路径 + key 与非法字符]
    D --> F[加 Lock 合并进全局 envData]
```

**解析规则（常用 .env 语法）**

| 规则 | 行为 | 备注 |
|---|---|---|
| 空行 / 整行注释 | 跳过前导空白；`#` 开头跳到行尾 | 缩进注释同样跳过 |
| `export` 前缀 | 仅识别**小写** `export`，其后为空白（空格/Tab 等）才剥离，可跟多个空白 | `exportKEY=v`、`export_FOO=v`、`export.FOO=v` 是普通 key；`export exportFoo=v` 只剥离一次；`EXPORT KEY=v` 因 key 含空白报错 |
| 分隔符 | 首个 `=` 或 `:` | `K=a=b` 的 value 是 `a=b`；`K: a=b` 的 value 是 `a=b` |
| key | 右侧裁剪空白，内部空白/非法字符在校验阶段拒绝 | 允许 Unicode 字母、数字、`_`、`.`；空 key（`=value`）报错 |
| 未加引号 value | 读取到行尾，裁剪两端空白；`#` 仅在**前一个字符是空白**时才开始行尾注释 | `value#literal`、`#literal`（`#` 在首位）都按字面量保留 |
| 单引号 value | 原样保留引号内文本（含换行），**不转义、不展开变量** | 支持跨行；`\'` 不终止引号，但保留反斜杠 |
| 双引号 value | 支持跨行；处理转义与变量展开 | 引号后同一行只允许空白/注释或下一条合法赋值，无法构成合法赋值时报错（如 `KEY="value" junk`） |
| 双引号转义 | `\n`→换行、`\r`→回车、`\\`→`\`、`\"`→`"`；未知转义 `\x` 去掉反斜杠（`\q`→`q`） | `\$` 保留给变量展开阶段 |
| 变量展开 | `$VAR`、`${VAR}`：仅大写字母、数字、下划线组成变量名；来源只有当前文件已解析的 key；未定义为空串 | 单引号内不展开；`\$` 与 `\${...}` 保留字面量；OS 环境变量不参与 |
| 重复 key | 同一文件内后出现的行覆盖先前的 | 写局部 map 时直接赋值 |
| 空值 | `KEY=`、`KEY=""`、`KEY=''` 存为 `""`，**键存在** | 不会删除键，也不会回退默认值/OS |
| 行尾 | 支持 LF、CRLF（解析前归一为 LF）与单独 CR；末尾可以没有换行 | 注释行按 LF 结束 |
| 首行 BOM | 首行首个非空白位置（含 BOM 前有空白）的 `\uFEFF` 被剥离 | 仅处理首行 |
| 单行长度 | 无 1MB 限制；也无文件总大小限制 | 长值与多行值均支持 |

**非法配置 fail-fast**：无 `=`/`:` 的行、空 key、非法 key 字符（连字符、引号、括号、空格等）、未闭合引号、引号后非法内容一律返回错误；**不输出完整行或 value**，避免密码/令牌进入日志（`unterminated quoted value`、`unexpected character "x" in variable name`、`key 不能为空`、`key "<k>" 含非法字符 '<c>'`）。

**原子合并**：解析与 key 校验先写入局部 map，整文件无错后才加锁合并；因此打开失败、读取失败、语法错误、非法 key 都不会修改已有数据。

**错误**：返回 `error`，消息前缀为 `打开 .env 文件失败: <path>: ...`（文件不存在/读取失败）或 `解析 .env 文件失败: <path>: ...`（语法/key 校验失败），均包含文件路径。

**行为约定**

- 只写入内部 `envData`，不写入进程环境变量（不调用 `os.Setenv`）；
- 多次加载时后加载覆盖先加载；`Env[T]` 查找顺序为 `envData` 优先于 OS 环境变量；
- 首行首个非空白位置的 BOM 被剥离；
- 空 key、key 内部空白一律报错；key 按 Unicode 字符校验，支持 `配置=value`；
- 错误脱敏，不含原始行/value；不限制单行长度。

## 存储语义（`.env` → `envData`）

| 输入 | 存储值 | `Env[string]` | `Env[int]` / 其他 |
|---|---|---|---|
| `PORT=8080` | `"8080"` | `"8080"` | `8080` |
| `NAME="my app"` | `my app` | `my app` | panic（非整型文本） |
| `PAD=007` | `"007"`（不归一化） | `"007"` | `7` |
| `EXP=1e3` | `"1e3"` | `"1e3"` | `float64` → `1000`；`int` → panic |
| `EMPTY=` | `""` | `""`（不是默认值） | panic（key 存在、解析失败） |
| `BASE=file` + `PATH=$BASE/x` | `PATH`=`"file/x"` | `"file/x"` | — |
| `DOC="a\nb"` | `a` 换行 `b` | 真实换行 | — |
| `NOEQUALS` | 返回错误（不合并） | — | — |
| `=v` | 返回错误（不合并） | — | — |

> **文本不归一化**：装载阶段不调用 `ParseInt/ParseFloat/ParseBool`，所以 `007`、`1e3`、`1.50`、`TRUE`、`+5` 都按解析后的文本原样保存；类型解析全部发生在读取时。

## 读取：`Env[T](key, def)`

查找顺序：

1. `envData[key]` 命中 → 直接 `castOrPanic(key, 值, def)`；
2. 未命中 → `os.LookupEnv(key)` 命中 → `castOrPanic(key, 值, def)`；
3. 都未命中 → 返回 `def`。

由于两条来源都是**文本**，同一字面量的转换结果与失败边界完全一致（不存在「.env 里是 int、OS 里是 string」的分裂）。

**读取结果二分**

| 情况 | 结果 |
|---|---|
| key 不存在（两处都没有） | 返回 `def` |
| key 存在、目标为 `string` / 具名 `string` | 恒成功，返回文本原值（`.env` 解析后文本或 OS 变量值） |
| key 存在、文本无法解析为 `T` | panic `*TypeMismatchError`（`Expected=T`、`Actual=string`） |
| key 存在、目标为接口类型且文本未实现该接口 | panic（接口目标只接受直接类型断言） |

**空值与 OS 回退**：`.env` 中 `KEY=` 属于「key 存在」，因此 `Env` 直接返回 `""` 或按解析失败 panic，**不会**再回退 OS 环境变量。

## `EnvAll()`

返回 `envData` 的直接引用（`map[string]string`，零拷贝），**不含** OS 环境变量。仅限只读：任何写入都会污染全局配置，并与并发 `Env` / `LoadEnv` 产生数据竞争。详见 [internals.md](internals.md) 的零拷贝取舍。

## 实现路径

| 行为 | 实现 |
|---|---|
| 读取文件、BOM 剥离、错误包装、原子合并 | `env.go:LoadEnv`、`env.go:stripFirstLineBOM` |
| 语法解析（语句/引号/注释/转义/展开） | `env.go:parseEnv`、`env.go:envStatementStart`、`env.go:envLocateKeyName`、`env.go:envExtractVarValue`、`env.go:expandEnvEscapes`、`env.go:expandEnvVariables` |
| key 后置校验 | `env.go:validateEnvKeys` |
| 查找顺序（envData → OS → def） | `env.go:Env` |
| 零拷贝导出 | `env.go:EnvAll` |
| 转换与 panic | `cast.go:cast`、`cast.go:castOrPanic` |

## 代码与测试锚点

| 能力 | 测试 |
|---|---|
| 基础赋值、空白、空值、多等号、重复 key | `TestLoadEnv_BasicAssignment`、`TestLoadEnv_BasicTypes` |
| export 前缀与 lookalike | `TestLoadEnv_ExportPrefixVariants` |
| 注释与 `#` 字面量边界 | `TestLoadEnv_Comments` |
| 引号、嵌套引号、跨行值 | `TestLoadEnv_QuotesAndMultiline` |
| 双引号转义、单引号字面量 | `TestLoadEnv_DoubleQuoteEscapes` |
| 变量展开与展开来源 | `TestLoadEnv_VariableExpansion`、`TestLoadEnv_ExpansionIgnoresOSEnv` |
| key 字符与 `=` / `:` 分隔符 | `TestLoadEnv_KeySyntaxAndDelimiters` |
| 非法输入 fail-fast | `TestLoadEnv_InvalidInputs` |
| 错误脱敏（不泄漏 value） | `TestLoadEnv_ErrorDoesNotLeakSensitiveValue` |
| LF / CRLF / CR / 无末尾换行 | `TestLoadEnv_LineEndings` |
| 有效语料完整解析、不写 OS 环境变量 | `TestLoadEnv_ValidCorpus` |
| 迁移风险语义 | `TestLoadEnv_MigrationRisks` |
| 超长行（取消 1MB 限制） | `TestLoadEnv_LongLine` |
| 多文件合并、后加载覆盖 | `TestLoadEnv_MergeMultipleFiles` |
| 首行 BOM 与 BOM 前空白 | `TestLoadEnv_Utf8Bom`、`TestLoadEnv_BOMIndentedFirstLine` |
| 打开失败/读取失败/错误含路径 | `TestLoadEnv_FileNotFound`、`TestLoadEnv_ReadDirectoryError` |
| 失败不污染已有数据 | `TestLoadEnv_FailureDoesNotPollute` |
| 文本保留（007/1e3/1.50/TRUE/+5） | `TestEnv_RawTextPreserved` |
| EnvAll 内容与类型 | `TestEnvAll` |
| `.env` 优先于 OS | `TestEnv_DotEnvOverridesOSEnv` |
| OS 回退与宽松转换 | `TestEnv_OsEnvFallback`、`TestEnv_OsEnvFallbackConversion` |
| 具名 string / 具名 bool | `TestEnv_NamedStringConversion`、`TestEnv_NamedBoolConversion` |
| Duration 必须带单位 | `TestEnv_DurationUnits` |
| 接口目标 panic | `TestEnv_NilInterfaceDefKeyExistsPanics` |

相关章节：[cast.md](cast.md)（文本→T 的完整规则）、[errors.md](errors.md)（panic 载荷与排查）、[conventions.md](conventions.md)（破坏性变更与迁移）。
