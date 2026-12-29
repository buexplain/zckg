package zchttp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/legacy"
)

// oaCreateUserReq 覆盖 OpenAPIMeta 嵌入、required、default、指针等场景
type oaCreateUserReq struct {
	OpenAPIMeta `tags:"User Management/Account" summary:"创建用户" description:"创建一个新的用户账户"`
	Name        string       `json:"name" nonzero:"true" description:"真实名字"`
	Nickname    string       `json:"nickname" default:"" description:"昵称"`
	Age         *int         `json:"age" description:"年龄"`
	MailboxList []*oaMailbox `json:"mailboxList" nonzero:"true" description:"可用的邮箱列表"`
	Company     *OaCompany   `json:"company" description:"供职的公司信息"`
	School      OaSchool     `json:"school" nonzero:"true" description:"就读的学校信息"`
	Family      []OaFamily   `json:"family" description:"家庭成员信息"`
}

type OaFamily struct {
	Name       string       `json:"name" nonzero:"true" description:"家庭成员名称"`
	Relation   string       `json:"relation" nonzero:"true" description:"家庭成员关系"`
	IsMinor    *bool        `json:"isMinor" description:"是否未成年" default:"true"`
	BankList   []OaBank     `json:"bankList" description:"家庭成员银行信息"`
	HealthInfo OaHealthInfo `json:"healthInfo" description:"家庭成员健康信息"`
}

type OaHealthInfo struct {
	Height int `json:"height" nonzero:"true" description:"身高"`
	Weight int `json:"weight" nonzero:"true" description:"体重"`
}

type OaBank struct {
	Name    string `json:"name" nonzero:"true" description:"银行名称"`
	Account string `json:"account" nonzero:"true" description:"银行账户"`
}

type OaSchool struct {
	Name    string `json:"name" nonzero:"true" description:"学校名称"`
	Address string `json:"address" description:"学校地址"`
}

type OaCompany struct {
	Name    string  `json:"name" nonzero:"true" description:"公司名称"`
	Address string  `json:"address" description:"公司地址"`
	Phone   string  `json:"phone"  description:"公司电话"`
	Email   *string `json:"email" nonzero:"false" description:"公司邮箱"`
}

type oaMailbox struct {
	Email    string  `json:"email" nonzero:"true"`
	Category *string `json:"category" default:"工作邮箱" example:"工作邮箱|个人邮箱|学校邮箱"`
}

type oaCreateUserRes struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// oaListReq 覆盖 query 参数、ignore、default、required、指针、切片
type oaListReq struct {
	Keyword string   `json:"keyword" default:""`
	Email   string   `json:"email" nonzero:"true"`
	Name    string   `json:"name"`
	Avatar  *string  `json:"avatar"`
	Tags    []string `json:"tags"`
	Hidden  string   `json:"hidden" ignore:"true"`
}

type oaListRes struct {
	Total int `json:"total"`
}

func oaCreateUser(_ context.Context, _ oaCreateUserReq) (oaCreateUserRes, error) {
	return oaCreateUserRes{}, nil
}

func oaList(_ context.Context, _ oaListReq) (oaListRes, error) {
	return oaListRes{}, nil
}

// oaQueryDefaultReq 含 default 标签的值类型/指针类型字段，用于验证 GET query 参数的 default 展示
type oaQueryDefaultReq struct {
	Page int    `json:"page" default:"1"`
	Sort string `json:"sort" default:"asc"`
	Size *int   `json:"size" default:"10"`
}

func oaQueryDefault(_ context.Context, _ oaQueryDefaultReq) (oaListRes, error) {
	return oaListRes{}, nil
}

// ---- 嵌套结构体与嵌套结构体切片 OpenAPI 文档测试 ----

type oaAddress struct {
	City   string `json:"city" nonzero:"true"`
	Street string `json:"street" description:"街道名称"`
}

type oaNestedReq struct {
	OpenAPIMeta `tags:"Nested" summary:"嵌套结构体请求"`
	Name        string    `json:"name" nonzero:"true"`
	Addr        oaAddress `json:"addr"`
	Tags        []string  `json:"tags" default:"go,test"`
}

type oaNestedRes struct {
	Name string `json:"name"`
}

func oaNestedHandler(_ context.Context, _ oaNestedReq) (oaNestedRes, error) {
	return oaNestedRes{}, nil
}

type oaNestedSliceReq struct {
	OpenAPIMeta `tags:"NestedSlice" summary:"嵌套结构体切片请求"`
	Name        string      `json:"name" nonzero:"true"`
	Addresses   []oaAddress `json:"addresses"`
}

type oaNestedSliceRes struct {
	Name string `json:"name"`
}

func oaNestedSliceHandler(_ context.Context, _ oaNestedSliceReq) (oaNestedSliceRes, error) {
	return oaNestedSliceRes{}, nil
}

// TestGenerateOpenAPI_NestedStruct 验证嵌套结构体在 OpenAPI 文档中正确生成独立 schema
func TestGenerateOpenAPI_NestedStruct(t *testing.T) {
	r := NewRouter()
	r.POST("/nested", oaNestedHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Nested Test", Version: "1.0.0"})

	// ---- 验证 schemas 中包含嵌套结构体的独立 schema ----
	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	// 嵌套结构体 oaAddress 应当有独立的 schema（而非内联展开）
	addrSchema, ok := schemas["oaAddress"]
	if !ok {
		t.Fatalf("oaAddress schema missing from components/schemas")
	}
	addrObj := addrSchema.(map[string]any)
	if addrObj["type"] != "object" {
		t.Errorf("oaAddress type = %v, want object", addrObj["type"])
	}
	addrProps := addrObj["properties"].(map[string]any)
	if _, ok := addrProps["city"]; !ok {
		t.Errorf("oaAddress.properties.city missing")
	}
	if _, ok := addrProps["street"]; !ok {
		t.Errorf("oaAddress.properties.street missing")
	}
	// required 字段
	addrRequired := addrObj["required"].([]any)
	if len(addrRequired) != 1 || addrRequired[0] != "city" {
		t.Errorf("oaAddress.required = %v, want [city]", addrRequired)
	}

	// oaNestedReq 中的 addr 字段应引用 $ref
	reqSchema, ok := schemas["oaNestedReq"]
	if !ok {
		t.Fatalf("oaNestedReq schema missing")
	}
	reqObj := reqSchema.(map[string]any)
	reqProps := reqObj["properties"].(map[string]any)
	addrField := reqProps["addr"].(map[string]any)
	if ref, ok := addrField["$ref"]; !ok || ref != "#/components/schemas/oaAddress" {
		t.Errorf("oaNestedReq.properties.addr.$ref = %v, want #/components/schemas/oaAddress", addrField)
	}

	// ---- 验证 POST requestBody 的 schema 引用 ----
	paths := doc["paths"].(map[string]any)
	nestedItem := paths["/nested"].(map[string]any)
	post := nestedItem["post"].(map[string]any)
	reqBody := post["requestBody"].(map[string]any)
	content := reqBody["content"].(map[string]any)
	jsonContent := content["application/json"].(map[string]any)
	bodySchema := jsonContent["schema"].(map[string]any)
	if ref, ok := bodySchema["$ref"]; !ok || ref != "#/components/schemas/oaNestedReq" {
		t.Errorf("requestBody.$ref = %v, want #/components/schemas/oaNestedReq", bodySchema)
	}

	// ---- 可序列化 ----
	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// TestGenerateOpenAPI_NestedStructSlice 验证嵌套结构体切片在 OpenAPI 文档中正确生成为 array($ref)
func TestGenerateOpenAPI_NestedStructSlice(t *testing.T) {
	r := NewRouter()
	r.POST("/nested-slice", oaNestedSliceHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Nested Slice Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	// oaAddress schema 必须存在（被切片元素引用）
	if _, ok := schemas["oaAddress"]; !ok {
		t.Fatalf("oaAddress schema should exist (referenced by array items)")
	}

	// oaNestedSliceReq 的 addresses 字段应为 array，items 引用 oaAddress
	reqSchema := schemas["oaNestedSliceReq"].(map[string]any)
	reqProps := reqSchema["properties"].(map[string]any)
	addrsField := reqProps["addresses"].(map[string]any)
	if addrsField["type"] != "array" {
		t.Errorf("addresses.type = %v, want array", addrsField["type"])
	}
	items := addrsField["items"].(map[string]any)
	if ref, ok := items["$ref"]; !ok || ref != "#/components/schemas/oaAddress" {
		t.Errorf("addresses.items.$ref = %v, want #/components/schemas/oaAddress", items)
	}

	// ---- 可序列化 ----
	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// ---- 嵌套结构体指针与嵌套结构体指针切片 OpenAPI 文档测试 ----

type oaNestedPtrReq struct {
	OpenAPIMeta `tags:"NestedPtr" summary:"嵌套结构体指针请求"`
	Name        string     `json:"name" nonzero:"true"`
	Addr        *oaAddress `json:"addr" nonzero:"true"`
}

type oaNestedPtrRes struct {
	Name string `json:"name"`
}

func oaNestedPtrHandler(_ context.Context, _ oaNestedPtrReq) (oaNestedPtrRes, error) {
	return oaNestedPtrRes{}, nil
}

// TestGenerateOpenAPI_NestedStructPtr 验证嵌套结构体指针的 OpenAPI 文档生成
// 指针类型应包裹 allOf + nullable，且 required 标签应在父级正确呈现
func TestGenerateOpenAPI_NestedStructPtr(t *testing.T) {
	r := NewRouter()
	r.POST("/nested-ptr", oaNestedPtrHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Nested Ptr Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	// oaAddress 嵌套类型的独立 schema 必须存在
	addrSchema, ok := schemas["oaAddress"]
	if !ok {
		t.Fatalf("oaAddress schema missing")
	}
	addrObj := addrSchema.(map[string]any)
	addrRequired := addrObj["required"].([]any)
	if len(addrRequired) != 1 || addrRequired[0] != "city" {
		t.Errorf("oaAddress.required = %v, want [city]", addrRequired)
	}

	// oaNestedPtrReq 的 required 列表应包含 addr（指针字段标记了 nonzero:"true"）
	reqSchema := schemas["oaNestedPtrReq"].(map[string]any)
	reqRequired := reqSchema["required"].([]any)
	foundAddr := false
	for _, r := range reqRequired {
		if r == "addr" {
			foundAddr = true
			break
		}
	}
	if !foundAddr {
		t.Errorf("oaNestedPtrReq.required = %v, should contain 'addr'", reqRequired)
	}

	// addr 字段是 *oaAddress 指针，应生成 nullable + allOf [$ref] 结构
	reqProps := reqSchema["properties"].(map[string]any)
	addrField := reqProps["addr"].(map[string]any)
	if addrField["nullable"] != true {
		t.Errorf("addr.nullable = %v, want true", addrField["nullable"])
	}
	allOf, ok := addrField["allOf"].([]any)
	if !ok || len(allOf) != 1 {
		t.Fatalf("addr.allOf = %v, want [{$ref}]", addrField)
	}
	allOfItem := allOf[0].(map[string]any)
	if ref, ok := allOfItem["$ref"]; !ok || ref != "#/components/schemas/oaAddress" {
		t.Errorf("addr.allOf[0].$ref = %v, want #/components/schemas/oaAddress", allOfItem)
	}

	// ---- 可序列化 ----
	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

type oaNestedPtrSliceReq struct {
	OpenAPIMeta `tags:"NestedPtrSlice" summary:"嵌套结构体指针切片请求"`
	Name        string       `json:"name" nonzero:"true"`
	Addresses   []*oaAddress `json:"addresses" nonzero:"true"`
}

type oaNestedPtrSliceRes struct {
	Name string `json:"name"`
}

func oaNestedPtrSliceHandler(_ context.Context, _ oaNestedPtrSliceReq) (oaNestedPtrSliceRes, error) {
	return oaNestedPtrSliceRes{}, nil
}

// TestGenerateOpenAPI_NestedStructPtrSlice 验证嵌套结构体指针切片的 OpenAPI 文档生成
// 指针切片元素应包裹 allOf + nullable，且 required 标签应在父级正确呈现
func TestGenerateOpenAPI_NestedStructPtrSlice(t *testing.T) {
	r := NewRouter()
	r.POST("/nested-ptr-slice", oaNestedPtrSliceHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Nested Ptr Slice Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	// oaAddress 嵌套类型的独立 schema 必须存在
	if _, ok := schemas["oaAddress"]; !ok {
		t.Fatalf("oaAddress schema should exist (referenced by array items)")
	}

	// oaNestedPtrSliceReq 的 required 列表应包含 addresses
	reqSchema := schemas["oaNestedPtrSliceReq"].(map[string]any)
	reqRequired := reqSchema["required"].([]any)
	foundAddrs := false
	for _, r := range reqRequired {
		if r == "addresses" {
			foundAddrs = true
			break
		}
	}
	if !foundAddrs {
		t.Errorf("oaNestedPtrSliceReq.required = %v, should contain 'addresses'", reqRequired)
	}

	// addresses 字段是 []*oaAddress，应为 array 类型
	reqProps := reqSchema["properties"].(map[string]any)
	addrsField := reqProps["addresses"].(map[string]any)
	if addrsField["type"] != "array" {
		t.Errorf("addresses.type = %v, want array", addrsField["type"])
	}

	// items 是 *oaAddress 指针，应生成 nullable + allOf [$ref]
	items := addrsField["items"].(map[string]any)
	if items["nullable"] != true {
		t.Errorf("addresses.items.nullable = %v, want true", items["nullable"])
	}
	allOf, ok := items["allOf"].([]any)
	if !ok || len(allOf) != 1 {
		t.Fatalf("addresses.items.allOf = %v, want [{$ref}]", items)
	}
	allOfItem := allOf[0].(map[string]any)
	if ref, ok := allOfItem["$ref"]; !ok || ref != "#/components/schemas/oaAddress" {
		t.Errorf("addresses.items.allOf[0].$ref = %v, want #/components/schemas/oaAddress", allOfItem)
	}

	// ---- 可序列化 ----
	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// ---- 结构体自引用（递归嵌套）OpenAPI 文档测试 ----

// Category 商品分类：Children 自引用形成树形嵌套
type Category struct {
	ID       int         `json:"id" nonzero:"true" description:"分类ID"`
	Name     string      `json:"name" nonzero:"true" description:"分类名称"`
	ParentID *int        `json:"parentId" description:"父分类ID"`
	Children []*Category `json:"children" description:"子分类列表"`
}

type categoryListReq struct {
	OpenAPIMeta `tags:"Category" summary:"获取分类树" description:"返回完整的商品分类树"`
	RootID      *int `json:"rootId" default:"0" description:"根分类ID，0表示一级分类"`
}

type categoryListRes struct {
	Categories []Category `json:"categories" description:"分类列表"`
}

func categoryList(_ context.Context, _ categoryListReq) (categoryListRes, error) {
	return categoryListRes{}, nil
}

// TestGenerateOpenAPI_SelfRef 验证自引用结构体的 OpenAPI 文档生成
func TestGenerateOpenAPI_SelfRef(t *testing.T) {
	r := NewRouter()
	r.GET("/categories", categoryList)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "SelfRef Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	// Category 只作 Res → schema 名为 CategoryResponse；独立 schema 必须存在（无无限递归）
	catSchema, ok := schemas["CategoryResponse"]
	if !ok {
		t.Fatalf("CategoryResponse schema missing — possible infinite recursion?")
	}
	catObj := catSchema.(map[string]any)
	if catObj["type"] != "object" {
		t.Errorf("CategoryResponse.type = %v, want object", catObj["type"])
	}

	catProps := catObj["properties"].(map[string]any)
	if _, ok := catProps["id"]; !ok {
		t.Errorf("CategoryResponse.properties.id missing")
	}
	if _, ok := catProps["name"]; !ok {
		t.Errorf("CategoryResponse.properties.name missing")
	}
	if _, ok := catProps["parentId"]; !ok {
		t.Errorf("CategoryResponse.properties.parentId missing")
	}

	// parentId: *int → integer + nullable
	pidField := catProps["parentId"].(map[string]any)
	if pidField["type"] != "integer" {
		t.Errorf("CategoryResponse.parentId.type = %v, want integer", pidField["type"])
	}
	if pidField["nullable"] != true {
		t.Errorf("CategoryResponse.parentId.nullable = %v, want true", pidField["nullable"])
	}

	// 关键：children 自引用字段
	childrenField := catProps["children"].(map[string]any)
	if childrenField["type"] != "array" {
		t.Errorf("CategoryResponse.children.type = %v, want array", childrenField["type"])
	}
	if childrenField["description"] != "子分类列表" {
		t.Errorf("CategoryResponse.children.description = %v, want 子分类列表", childrenField["description"])
	}

	// children.items: []*Category → nullable + allOf[$ref: Category]（自引用）
	childrenItems := childrenField["items"].(map[string]any)
	if childrenItems["nullable"] != true {
		t.Errorf("CategoryResponse.children.items.nullable = %v, want true", childrenItems["nullable"])
	}
	childrenAllOf, ok := childrenItems["allOf"].([]any)
	if !ok || len(childrenAllOf) != 1 {
		t.Fatalf("Category.children.items.allOf = %v, want [{$ref}]", childrenItems)
	}
	allOfItem := childrenAllOf[0].(map[string]any)
	if ref, ok := allOfItem["$ref"]; !ok || ref != "#/components/schemas/CategoryResponse" {
		t.Errorf("CategoryResponse.children.items.allOf[0].$ref = %v, want #/components/schemas/CategoryResponse (self-ref)", allOfItem)
	}

	// 响应角色不输出 required：nonzero 仅请求侧有校验语义，响应不读该标签
	if _, has := catObj["required"]; has {
		t.Errorf("响应 schema 不应输出 required，实际: %v", catObj["required"])
	}

	// 响应中 Categories 通过 categoryListResResponse schema 间接引用 CategoryResponse
	resSchema, ok := schemas["categoryListResResponse"]
	if !ok {
		t.Fatalf("categoryListResResponse schema missing")
	}
	resObj := resSchema.(map[string]any)
	resProps := resObj["properties"].(map[string]any)
	catsField := resProps["categories"].(map[string]any)
	if catsField["type"] != "array" {
		t.Errorf("categoryListRes.categories.type = %v, want array", catsField["type"])
	}
	catsItems := catsField["items"].(map[string]any)
	if ref, ok := catsItems["$ref"]; !ok || ref != "#/components/schemas/CategoryResponse" {
		t.Errorf("categoryListRes.categories.items.$ref = %v, want #/components/schemas/CategoryResponse", catsItems)
	}

	// 可序列化（确保无循环引用）
	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// TestGenerateOpenAPI_Routing 验证路由元信息：openapi 版本、paths、tags、summary、requestBody、responses、schema 存在性
func TestGenerateOpenAPI_Routing(t *testing.T) {
	r := NewRouter()
	r.POST("/users", oaCreateUser)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Test API", Version: "1.0.0"})

	if doc["openapi"] != "3.0.3" {
		t.Fatalf("openapi version = %v, want 3.0.3", doc["openapi"])
	}

	paths, ok := doc["paths"].(map[string]any)
	if !ok {
		t.Fatalf("paths missing or wrong type")
	}
	usersItem, ok := paths["/users"].(map[string]any)
	if !ok {
		t.Fatalf("/users path missing")
	}

	// POST /users 的 tags、summary、requestBody、responses
	post, ok := usersItem["post"].(map[string]any)
	if !ok {
		t.Fatalf("post operation missing")
	}
	tags, ok := post["tags"].([]any)
	if !ok || len(tags) != 2 || tags[0] != "User Management" || tags[1] != "Account" {
		t.Fatalf("tags = %v, want [User Management Account]", post["tags"])
	}
	if post["summary"] != "创建用户" {
		t.Fatalf("summary = %v, want 创建用户", post["summary"])
	}
	if _, ok := post["requestBody"]; !ok {
		t.Fatalf("requestBody missing for POST")
	}
	postResp, ok := post["responses"].(map[string]any)
	if !ok {
		t.Fatalf("responses missing for POST")
	}
	if _, ok := postResp["200"]; !ok {
		t.Fatalf("POST should respond 200, got %v", postResp)
	}

	// 验证 schemas 存在
	comps, ok := doc["components"].(map[string]any)
	if !ok {
		t.Fatalf("components missing")
	}
	schemas, ok := comps["schemas"].(map[string]any)
	if !ok {
		t.Fatalf("schemas missing")
	}
	if _, ok := schemas["oaCreateUserReq"]; !ok {
		t.Errorf("oaCreateUserReq schema missing")
	}
	if _, ok := schemas["Response_oaCreateUserRes"]; !ok {
		t.Errorf("Response_oaCreateUserRes schema missing")
	}

	// 可序列化
	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// TestGenerateOpenAPI_QueryRequired 验证 GET query 参数的 required 判定规则：
// ignore → 不出现、有 default → optional、nonzero:"true" → required、指针/切片 → optional
func TestGenerateOpenAPI_QueryRequired(t *testing.T) {
	r := NewRouter()
	r.GET("/users", oaList)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Test API", Version: "1.0.0"})

	paths := doc["paths"].(map[string]any)
	usersItem := paths["/users"].(map[string]any)
	get, ok := usersItem["get"].(map[string]any)
	if !ok {
		t.Fatalf("get operation missing")
	}
	params, ok := get["parameters"].([]any)
	if !ok {
		t.Fatalf("parameters missing for GET")
	}
	requiredByName := map[string]bool{}
	for _, p := range params {
		pm := p.(map[string]any)
		requiredByName[pm["name"].(string)] = pm["required"].(bool)
	}
	if _, seen := requiredByName["hidden"]; seen {
		t.Errorf("hidden should be ignored")
	}
	if requiredByName["keyword"] {
		t.Errorf("keyword has default, should be optional")
	}
	if !requiredByName["email"] {
		t.Errorf("email required:true, should be required")
	}
	if requiredByName["name"] {
		t.Errorf("name has no required tag, should be optional")
	}
	if requiredByName["avatar"] {
		t.Errorf("avatar is pointer, should be optional")
	}
	if requiredByName["tags"] {
		t.Errorf("tags is slice, should be optional")
	}
}

// TestGenerateOpenAPI_QueryParamDefault 验证 GET query 参数的 default 展示：
// 顶层 Req 属于值嵌套路径，注册阶段模板预填可靠，值类型与指针类型字段均应展示 default
func TestGenerateOpenAPI_QueryParamDefault(t *testing.T) {
	r := NewRouter()
	r.GET("/query-default", oaQueryDefault)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Test API", Version: "1.0.0"})

	paths := doc["paths"].(map[string]any)
	item := paths["/query-default"].(map[string]any)
	get := item["get"].(map[string]any)
	params, ok := get["parameters"].([]any)
	if !ok {
		t.Fatalf("parameters missing for GET")
	}
	schemaByName := map[string]map[string]any{}
	for _, p := range params {
		pm := p.(map[string]any)
		schemaByName[pm["name"].(string)] = pm["schema"].(map[string]any)
	}

	if got := schemaByName["page"]["default"]; got != int64(1) {
		t.Errorf("page.default = %v, want 1", got)
	}
	if got := schemaByName["sort"]["default"]; got != "asc" {
		t.Errorf("sort.default = %v, want asc", got)
	}
	if got := schemaByName["size"]["default"]; got != int64(10) {
		t.Errorf("size.default = %v, want 10", got)
	}
}

// TestGenerateOpenAPI_PtrSliceElementSchema 验证指针切片元素 oaMailbox 的独立 schema：
// default/example 传播、required 列表（有 default 的字段不进 required）
func TestGenerateOpenAPI_PtrSliceElementSchema(t *testing.T) {
	r := NewRouter()
	r.POST("/users", oaCreateUser)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Test API", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	mailboxSchema, ok := schemas["oaMailbox"]
	if !ok {
		t.Fatalf("oaMailbox schema missing")
	}
	mailboxObj := mailboxSchema.(map[string]any)
	if mailboxObj["type"] != "object" {
		t.Errorf("oaMailbox.type = %v, want object", mailboxObj["type"])
	}
	mailboxProps := mailboxObj["properties"].(map[string]any)
	if _, ok := mailboxProps["email"]; !ok {
		t.Errorf("oaMailbox.properties.email missing")
	}
	catField := mailboxProps["category"].(map[string]any)
	if catField["type"] != "string" {
		t.Errorf("oaMailbox.category.type = %v, want string", catField["type"])
	}
	if catField["default"] != "工作邮箱" {
		t.Errorf("oaMailbox.category.default = %v, want 工作邮箱", catField["default"])
	}
	// example 中包含 |，coerceExample 对 string 类型原样保留
	if catField["example"] != "工作邮箱|个人邮箱|学校邮箱" {
		t.Errorf("oaMailbox.category.example = %v, want 工作邮箱|个人邮箱|学校邮箱", catField["example"])
	}
	// required 列表：仅 email（category 有 default 不进入 required）
	mailboxRequired := mailboxObj["required"].([]any)
	if len(mailboxRequired) != 1 || mailboxRequired[0] != "email" {
		t.Errorf("oaMailbox.required = %v, want [email]", mailboxRequired)
	}
}

// TestGenerateOpenAPI_PointerNestedSchema 验证指针嵌套 OaCompany 的独立 schema：
// string 字段带 description、*string → nullable、required:"false" → 不进 required
func TestGenerateOpenAPI_PointerNestedSchema(t *testing.T) {
	r := NewRouter()
	r.POST("/users", oaCreateUser)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Test API", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	companySchema, ok := schemas["OaCompany"]
	if !ok {
		t.Fatalf("OaCompany schema missing")
	}
	companyObj := companySchema.(map[string]any)
	if companyObj["type"] != "object" {
		t.Errorf("OaCompany.type = %v, want object", companyObj["type"])
	}
	companyProps := companyObj["properties"].(map[string]any)

	// name: required, with description
	nameField := companyProps["name"].(map[string]any)
	if nameField["type"] != "string" {
		t.Errorf("OaCompany.name.type = %v, want string", nameField["type"])
	}
	if nameField["description"] != "公司名称" {
		t.Errorf("OaCompany.name.description = %v, want 公司名称", nameField["description"])
	}

	// email: *string with required:"false" → nullable string, NOT in required
	emailField := companyProps["email"].(map[string]any)
	if emailField["type"] != "string" {
		t.Errorf("OaCompany.email.type = %v, want string", emailField["type"])
	}
	if emailField["nullable"] != true {
		t.Errorf("OaCompany.email.nullable = %v, want true", emailField["nullable"])
	}
	if emailField["description"] != "公司邮箱" {
		t.Errorf("OaCompany.email.description = %v, want 公司邮箱", emailField["description"])
	}

	// required: 仅 name（email 为 required:"false"，不进入）
	companyRequired := companyObj["required"].([]any)
	if len(companyRequired) != 1 || companyRequired[0] != "name" {
		t.Errorf("OaCompany.required = %v, want [name]", companyRequired)
	}
}

// TestGenerateOpenAPI_ValueNestedSchema 验证值类型嵌套 OaSchool 的独立 schema：
// 字段应有正确的 description、required 仅包含标记 nonzero:"true" 且无 default 的字段
func TestGenerateOpenAPI_ValueNestedSchema(t *testing.T) {
	r := NewRouter()
	r.POST("/users", oaCreateUser)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Test API", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	schoolSchema, ok := schemas["OaSchool"]
	if !ok {
		t.Fatalf("OaSchool schema missing")
	}
	schoolObj := schoolSchema.(map[string]any)
	if schoolObj["type"] != "object" {
		t.Errorf("OaSchool.type = %v, want object", schoolObj["type"])
	}
	schoolProps := schoolObj["properties"].(map[string]any)
	if _, ok := schoolProps["name"]; !ok {
		t.Errorf("OaSchool.properties.name missing")
	}
	if _, ok := schoolProps["address"]; !ok {
		t.Errorf("OaSchool.properties.address missing")
	}
	schoolNameField := schoolProps["name"].(map[string]any)
	if schoolNameField["description"] != "学校名称" {
		t.Errorf("OaSchool.name.description = %v, want 学校名称", schoolNameField["description"])
	}
	// required: 仅 name（address 无 required/default）
	schoolRequired := schoolObj["required"].([]any)
	if len(schoolRequired) != 1 || schoolRequired[0] != "name" {
		t.Errorf("OaSchool.required = %v, want [name]", schoolRequired)
	}
}

// TestGenerateOpenAPI_MultiLevelNestedSchema 验证多层递归嵌套的独立 schema：
// OaFamily（值类型切片元素）→ OaBank（值类型切片）+ OaHealthInfo（值类型）
// 覆盖：description 传播、bool default、required 传播、$ref 引用
func TestGenerateOpenAPI_MultiLevelNestedSchema(t *testing.T) {
	r := NewRouter()
	r.POST("/users", oaCreateUser)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Test API", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	// ---- OaFamily ----
	familySchema, ok := schemas["OaFamily"]
	if !ok {
		t.Fatalf("OaFamily schema missing")
	}
	familyObj := familySchema.(map[string]any)
	if familyObj["type"] != "object" {
		t.Errorf("OaFamily.type = %v, want object", familyObj["type"])
	}
	familyProps := familyObj["properties"].(map[string]any)
	if _, ok := familyProps["name"]; !ok {
		t.Errorf("OaFamily.properties.name missing")
	}
	if _, ok := familyProps["relation"]; !ok {
		t.Errorf("OaFamily.properties.relation missing")
	}
	if _, ok := familyProps["isMinor"]; !ok {
		t.Errorf("OaFamily.properties.isMinor missing")
	}
	if _, ok := familyProps["bankList"]; !ok {
		t.Errorf("OaFamily.properties.bankList missing")
	}
	if _, ok := familyProps["healthInfo"]; !ok {
		t.Errorf("OaFamily.properties.healthInfo missing")
	}

	// description 传播
	famNameField := familyProps["name"].(map[string]any)
	if famNameField["description"] != "家庭成员名称" {
		t.Errorf("OaFamily.name.description = %v, want 家庭成员名称", famNameField["description"])
	}
	famRelField := familyProps["relation"].(map[string]any)
	if famRelField["description"] != "家庭成员关系" {
		t.Errorf("OaFamily.relation.description = %v, want 家庭成员关系", famRelField["description"])
	}

	// isMinor: bool, default:"true" → 不进入 required
	isMinorField := familyProps["isMinor"].(map[string]any)
	if isMinorField["type"] != "boolean" {
		t.Errorf("OaFamily.isMinor.type = %v, want boolean", isMinorField["type"])
	}
	if isMinorField["default"] != true {
		t.Errorf("OaFamily.isMinor.default = %v, want true", isMinorField["default"])
	}
	if isMinorField["description"] != "是否未成年" {
		t.Errorf("OaFamily.isMinor.description = %v, want 是否未成年", isMinorField["description"])
	}

	// bankList: []OaBank → array, items $ref
	bankListField := familyProps["bankList"].(map[string]any)
	if bankListField["type"] != "array" {
		t.Errorf("OaFamily.bankList.type = %v, want array", bankListField["type"])
	}
	if bankListField["description"] != "家庭成员银行信息" {
		t.Errorf("OaFamily.bankList.description = %v, want 家庭成员银行信息", bankListField["description"])
	}
	blItems := bankListField["items"].(map[string]any)
	if ref, ok := blItems["$ref"]; !ok || ref != "#/components/schemas/OaBank" {
		t.Errorf("OaFamily.bankList.items.$ref = %v, want #/components/schemas/OaBank", blItems)
	}

	// healthInfo: OaHealthInfo 值类型 → $ref（带 description 时由 allOf 承载）
	hiField := familyProps["healthInfo"].(map[string]any)
	if hiField["description"] != "家庭成员健康信息" {
		t.Errorf("OaFamily.healthInfo.description = %v, want 家庭成员健康信息", hiField["description"])
	}
	assertSchemaRef(t, hiField, "#/components/schemas/OaHealthInfo", "OaFamily.healthInfo")

	// required: 仅 name、relation（isMinor 有 default，bankList/healthInfo 无 required）
	familyRequired := familyObj["required"].([]any)
	if len(familyRequired) != 2 {
		t.Errorf("OaFamily.required = %v, want [name, relation]", familyRequired)
	}
	hasFamName, hasFamRel := false, false
	for _, r := range familyRequired {
		if r == "name" {
			hasFamName = true
		}
		if r == "relation" {
			hasFamRel = true
		}
	}
	if !hasFamName || !hasFamRel {
		t.Errorf("OaFamily.required = %v, must contain [name, relation]", familyRequired)
	}

	// ---- OaBank ----
	bankSchema, ok := schemas["OaBank"]
	if !ok {
		t.Fatalf("OaBank schema missing")
	}
	bankObj := bankSchema.(map[string]any)
	if bankObj["type"] != "object" {
		t.Errorf("OaBank.type = %v, want object", bankObj["type"])
	}
	bankProps := bankObj["properties"].(map[string]any)
	if _, ok := bankProps["name"]; !ok {
		t.Errorf("OaBank.properties.name missing")
	}
	if _, ok := bankProps["account"]; !ok {
		t.Errorf("OaBank.properties.account missing")
	}
	if bankProps["name"].(map[string]any)["description"] != "银行名称" {
		t.Errorf("OaBank.name.description = %v, want 银行名称", bankProps["name"])
	}
	if bankProps["account"].(map[string]any)["description"] != "银行账户" {
		t.Errorf("OaBank.account.description = %v, want 银行账户", bankProps["account"])
	}
	bankRequired := bankObj["required"].([]any)
	if len(bankRequired) != 2 {
		t.Errorf("OaBank.required = %v, want [name, account]", bankRequired)
	}

	// ---- OaHealthInfo ----
	hiSchema, ok := schemas["OaHealthInfo"]
	if !ok {
		t.Fatalf("OaHealthInfo schema missing")
	}
	hiObj := hiSchema.(map[string]any)
	if hiObj["type"] != "object" {
		t.Errorf("OaHealthInfo.type = %v, want object", hiObj["type"])
	}
	hiProps := hiObj["properties"].(map[string]any)
	if _, ok := hiProps["height"]; !ok {
		t.Errorf("OaHealthInfo.properties.height missing")
	}
	if _, ok := hiProps["weight"]; !ok {
		t.Errorf("OaHealthInfo.properties.weight missing")
	}
	if hiProps["height"].(map[string]any)["description"] != "身高" {
		t.Errorf("OaHealthInfo.height.description = %v, want 身高", hiProps["height"])
	}
	if hiProps["weight"].(map[string]any)["description"] != "体重" {
		t.Errorf("OaHealthInfo.weight.description = %v, want 体重", hiProps["weight"])
	}
	hiRequired := hiObj["required"].([]any)
	if len(hiRequired) != 2 {
		t.Errorf("OaHealthInfo.required = %v, want [height, weight]", hiRequired)
	}
}

// TestGenerateOpenAPI_ReqNestedFields 验证请求体 oaCreateUserReq 中各维度的嵌套字段结构：
// []*T → array + items: nullable + allOf[$ref]; *T → nullable + allOf[$ref];
// T → 直接 $ref; []T → array + items: $ref; 父级 required 列表校验
func TestGenerateOpenAPI_ReqNestedFields(t *testing.T) {
	r := NewRouter()
	r.POST("/users", oaCreateUser)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Test API", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	reqSchema := schemas["oaCreateUserReq"].(map[string]any)
	reqProps := reqSchema["properties"].(map[string]any)

	// mailboxList: []*oaMailbox → array, items 为 nullable + allOf [$ref]
	mbField := reqProps["mailboxList"].(map[string]any)
	if mbField["type"] != "array" {
		t.Errorf("mailboxList.type = %v, want array", mbField["type"])
	}
	if mbField["description"] != "可用的邮箱列表" {
		t.Errorf("mailboxList.description = %v, want 可用的邮箱列表", mbField["description"])
	}
	mbItems := mbField["items"].(map[string]any)
	if mbItems["nullable"] != true {
		t.Errorf("mailboxList.items.nullable = %v, want true", mbItems["nullable"])
	}
	mbAllOf, ok := mbItems["allOf"].([]any)
	if !ok || len(mbAllOf) != 1 {
		t.Fatalf("mailboxList.items.allOf = %v, want [{$ref}]", mbItems)
	}
	if ref, ok := mbAllOf[0].(map[string]any)["$ref"]; !ok || ref != "#/components/schemas/oaMailbox" {
		t.Errorf("mailboxList.items.allOf[0].$ref = %v, want #/components/schemas/oaMailbox", mbAllOf[0])
	}

	// company: *OaCompany → nullable + allOf [$ref]
	compField := reqProps["company"].(map[string]any)
	if compField["nullable"] != true {
		t.Errorf("company.nullable = %v, want true", compField["nullable"])
	}
	if compField["description"] != "供职的公司信息" {
		t.Errorf("company.description = %v, want 供职的公司信息", compField["description"])
	}
	compAllOf, ok := compField["allOf"].([]any)
	if !ok || len(compAllOf) != 1 {
		t.Fatalf("company.allOf = %v, want [{$ref}]", compField)
	}
	if ref, ok := compAllOf[0].(map[string]any)["$ref"]; !ok || ref != "#/components/schemas/OaCompany" {
		t.Errorf("company.allOf[0].$ref = %v, want #/components/schemas/OaCompany", compAllOf[0])
	}

	// school: OaSchool 值类型嵌套 → $ref + description 由 allOf 承载（非 nullable）
	schField := reqProps["school"].(map[string]any)
	if schField["description"] != "就读的学校信息" {
		t.Errorf("school.description = %v, want 就读的学校信息", schField["description"])
	}
	assertSchemaRef(t, schField, "#/components/schemas/OaSchool", "school")

	// family: []OaFamily → array, items 为直接 $ref（值类型切片，非 nullable）
	famField := reqProps["family"].(map[string]any)
	if famField["type"] != "array" {
		t.Errorf("family.type = %v, want array", famField["type"])
	}
	if famField["description"] != "家庭成员信息" {
		t.Errorf("family.description = %v, want 家庭成员信息", famField["description"])
	}
	famItems := famField["items"].(map[string]any)
	if ref, ok := famItems["$ref"]; !ok || ref != "#/components/schemas/OaFamily" {
		t.Errorf("family.items.$ref = %v, want #/components/schemas/OaFamily", famItems)
	}

	// required: name, mailboxList, school（均标记 nonzero:"true"），不含 company、family（未标记 required）
	reqRequired := reqSchema["required"].([]any)
	hasName, hasMB, hasComp, hasSchool := false, false, false, false
	for _, r := range reqRequired {
		switch r {
		case "name":
			hasName = true
		case "mailboxList":
			hasMB = true
		case "company":
			hasComp = true
		case "school":
			hasSchool = true
		}
	}
	if !hasName {
		t.Errorf("oaCreateUserReq.required = %v, should contain 'name'", reqRequired)
	}
	if !hasMB {
		t.Errorf("oaCreateUserReq.required = %v, should contain 'mailboxList'", reqRequired)
	}
	if hasComp {
		t.Errorf("oaCreateUserReq.required = %v, should NOT contain 'company'", reqRequired)
	}
	if !hasSchool {
		t.Errorf("oaCreateUserReq.required = %v, should contain 'school'", reqRequired)
	}
	// family 未标记 required，不应出现在 required 列表中
	for _, r := range reqRequired {
		if r == "family" {
			t.Errorf("oaCreateUserReq.required = %v, should NOT contain 'family'", reqRequired)
		}
	}
}

// ---- 响应嵌套结构体 OpenAPI 文档测试 ----

// resNestedInfo 响应值类型嵌套
type resNestedInfo struct {
	Code    string `json:"code" nonzero:"true" description:"信息编码"`
	Message string `json:"message" description:"信息内容"`
}

// resNestedTag 响应值类型切片元素
type resNestedTag struct {
	ID   int    `json:"id" nonzero:"true" description:"标签ID"`
	Name string `json:"name" description:"标签名称"`
}

// resNestedDetail 响应指针类型切片元素
type resNestedDetail struct {
	Address string  `json:"address" nonzero:"true" description:"详细地址"`
	ZipCode *string `json:"zipCode" default:"000000" description:"邮编"`
}

// resNestedUser 覆盖四维响应嵌套：值类型 Info、指针类型 Manager（自引用）、值切片 Tags、指针切片 Details
type resNestedUser struct {
	ID      int                `json:"id" nonzero:"true" description:"用户ID"`
	Name    string             `json:"name" nonzero:"true" description:"用户名"`
	Info    resNestedInfo      `json:"info" description:"用户扩展信息"`
	Manager *resNestedUser     `json:"manager" description:"直属上级"`
	Tags    []resNestedTag     `json:"tags" description:"用户标签"`
	Details []*resNestedDetail `json:"details" description:"地址明细"`
}

type resNestedReq struct {
	OpenAPIMeta `tags:"ResNested" summary:"获取嵌套响应"`
	ID          int `json:"id" nonzero:"true"`
}

func resNestedHandler(_ context.Context, _ resNestedReq) (resNestedUser, error) {
	return resNestedUser{}, nil
}

// TestGenerateOpenAPI_ResNested 验证响应体嵌套结构体的 OpenAPI 文档生成：
// Response_ 包装层、值类型/指针/值切片/指针切片嵌套、自引用、description 传播；
// 全部类型只作 Res → 数据 schema 名带 Response 后缀，且不输出 required/default
func TestGenerateOpenAPI_ResNested(t *testing.T) {
	r := NewRouter()
	r.GET("/res-nested", resNestedHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Res Nested Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	// ---- Response_resNestedUser 包装层 ----
	wrapSchema, ok := schemas["Response_resNestedUser"]
	if !ok {
		t.Fatalf("Response_resNestedUser schema missing")
	}
	wrapObj := wrapSchema.(map[string]any)
	wrapProps := wrapObj["properties"].(map[string]any)
	// data 字段应引用 resNestedUser
	dataField := wrapProps["data"].(map[string]any)
	if ref, ok := dataField["$ref"]; !ok || ref != "#/components/schemas/resNestedUserResponse" {
		t.Errorf("Response_resNestedUser.data.$ref = %v, want #/components/schemas/resNestedUserResponse", dataField)
	}
	// code/message 基本字段存在
	if codeField := wrapProps["code"].(map[string]any); codeField["type"] != "integer" {
		t.Errorf("Response_resNestedUser.code.type = %v, want integer", codeField["type"])
	}
	if msgField := wrapProps["message"].(map[string]any); msgField["type"] != "string" {
		t.Errorf("Response_resNestedUser.message.type = %v, want string", msgField["type"])
	}

	// ---- resNestedUserResponse schema（嵌套字段结构）----
	userSchema, ok := schemas["resNestedUserResponse"]
	if !ok {
		t.Fatalf("resNestedUser schema missing")
	}
	userObj := userSchema.(map[string]any)
	userProps := userObj["properties"].(map[string]any)

	// info: resNestedInfo 值类型 → $ref + description 由 allOf 承载
	infoField := userProps["info"].(map[string]any)
	if infoField["description"] != "用户扩展信息" {
		t.Errorf("resNestedUserResponse.info.description = %v, want 用户扩展信息", infoField["description"])
	}
	assertSchemaRef(t, infoField, "#/components/schemas/resNestedInfoResponse", "resNestedUserResponse.info")

	// manager: *resNestedUser 指针（自引用）→ nullable + allOf[$ref]
	mgrField := userProps["manager"].(map[string]any)
	if mgrField["nullable"] != true {
		t.Errorf("resNestedUserResponse.manager.nullable = %v, want true", mgrField["nullable"])
	}
	if mgrField["description"] != "直属上级" {
		t.Errorf("resNestedUserResponse.manager.description = %v, want 直属上级", mgrField["description"])
	}
	mgrAllOf, ok := mgrField["allOf"].([]any)
	if !ok || len(mgrAllOf) != 1 {
		t.Fatalf("resNestedUser.manager.allOf = %v, want [{$ref}]", mgrField)
	}
	if ref, ok := mgrAllOf[0].(map[string]any)["$ref"]; !ok || ref != "#/components/schemas/resNestedUserResponse" {
		t.Errorf("resNestedUserResponse.manager.allOf[0].$ref = %v, want #/components/schemas/resNestedUserResponse (self-ref)", mgrAllOf[0])
	}

	// tags: []resNestedTag 值类型切片 → array, items 为 $ref
	tagsField := userProps["tags"].(map[string]any)
	if tagsField["type"] != "array" {
		t.Errorf("resNestedUserResponse.tags.type = %v, want array", tagsField["type"])
	}
	if tagsField["description"] != "用户标签" {
		t.Errorf("resNestedUserResponse.tags.description = %v, want 用户标签", tagsField["description"])
	}
	tagsItems := tagsField["items"].(map[string]any)
	if ref, ok := tagsItems["$ref"]; !ok || ref != "#/components/schemas/resNestedTagResponse" {
		t.Errorf("resNestedUserResponse.tags.items.$ref = %v, want #/components/schemas/resNestedTagResponse", tagsItems)
	}

	// details: []*resNestedDetail 指针切片 → array, items 为 nullable + allOf[$ref]
	detField := userProps["details"].(map[string]any)
	if detField["type"] != "array" {
		t.Errorf("resNestedUserResponse.details.type = %v, want array", detField["type"])
	}
	if detField["description"] != "地址明细" {
		t.Errorf("resNestedUserResponse.details.description = %v, want 地址明细", detField["description"])
	}
	detItems := detField["items"].(map[string]any)
	if detItems["nullable"] != true {
		t.Errorf("resNestedUserResponse.details.items.nullable = %v, want true", detItems["nullable"])
	}
	detAllOf, ok := detItems["allOf"].([]any)
	if !ok || len(detAllOf) != 1 {
		t.Fatalf("resNestedUser.details.items.allOf = %v, want [{$ref}]", detItems)
	}
	if ref, ok := detAllOf[0].(map[string]any)["$ref"]; !ok || ref != "#/components/schemas/resNestedDetailResponse" {
		t.Errorf("resNestedUserResponse.details.items.allOf[0].$ref = %v, want #/components/schemas/resNestedDetailResponse", detAllOf[0])
	}

	// 响应角色不输出 required
	if _, has := userObj["required"]; has {
		t.Errorf("响应 schema 不应输出 required，实际: %v", userObj["required"])
	}

	// ---- 子 schema：resNestedInfo（值类型嵌套）----
	infoSchema, ok := schemas["resNestedInfoResponse"]
	if !ok {
		t.Fatalf("resNestedInfo schema missing")
	}
	infoObj := infoSchema.(map[string]any)
	infoProps := infoObj["properties"].(map[string]any)
	if infoProps["code"].(map[string]any)["description"] != "信息编码" {
		t.Errorf("resNestedInfoResponse.code.description = %v, want 信息编码", infoProps["code"])
	}
	if infoProps["message"].(map[string]any)["description"] != "信息内容" {
		t.Errorf("resNestedInfoResponse.message.description = %v, want 信息内容", infoProps["message"])
	}
	if _, has := infoObj["required"]; has {
		t.Errorf("响应 schema 不应输出 required，实际: %v", infoObj["required"])
	}

	// ---- 子 schema：resNestedTag（值切片元素）----
	tagSchema, ok := schemas["resNestedTagResponse"]
	if !ok {
		t.Fatalf("resNestedTag schema missing")
	}
	tagObj := tagSchema.(map[string]any)
	tagProps := tagObj["properties"].(map[string]any)
	if tagProps["id"].(map[string]any)["description"] != "标签ID" {
		t.Errorf("resNestedTagResponse.id.description = %v, want 标签ID", tagProps["id"])
	}
	if tagProps["name"].(map[string]any)["description"] != "标签名称" {
		t.Errorf("resNestedTagResponse.name.description = %v, want 标签名称", tagProps["name"])
	}
	if _, has := tagObj["required"]; has {
		t.Errorf("响应 schema 不应输出 required，实际: %v", tagObj["required"])
	}

	// ---- 子 schema：resNestedDetail（指针切片元素，有 default）----
	detailSchema, ok := schemas["resNestedDetailResponse"]
	if !ok {
		t.Fatalf("resNestedDetail schema missing")
	}
	detailObj := detailSchema.(map[string]any)
	detailProps := detailObj["properties"].(map[string]any)
	if detailProps["address"].(map[string]any)["description"] != "详细地址" {
		t.Errorf("resNestedDetailResponse.address.description = %v, want 详细地址", detailProps["address"])
	}
	// 响应角色不展示 default（无"缺省值"语义），纯文档标签 description 照常生效
	zipField := detailProps["zipCode"].(map[string]any)
	if _, has := zipField["default"]; has {
		t.Errorf("响应 schema 不应展示 default，实际: %v", zipField["default"])
	}
	if zipField["description"] != "邮编" {
		t.Errorf("resNestedDetailResponse.zipCode.description = %v, want 邮编", zipField["description"])
	}
	if _, has := detailObj["required"]; has {
		t.Errorf("响应 schema 不应输出 required，实际: %v", detailObj["required"])
	}

	// ---- 可序列化（确保自引用不产生循环）----
	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// ---- 嵌套值类型结构体中 default 的文档展示 ----

type oaSchoolWithDefault struct {
	Name    string  `json:"name" default:"巡天大学" nonzero:"true" description:"学校名称"`
	Address *string `json:"address" default:"银河系" description:"学校地址"`
}

type oaSchoolDefaultReq struct {
	OpenAPIMeta `tags:"SchoolDefault" summary:"测试值类型default展示"`
	Nickname    string              `json:"nickname" default:"无情剑客" description:"昵称"`
	School      oaSchoolWithDefault `json:"school" nonzero:"true" description:"就读的学校信息"`
}

type oaSchoolDefaultRes struct {
	OK bool `json:"ok"`
}

func oaSchoolDefaultHandler(_ context.Context, _ oaSchoolDefaultReq) (oaSchoolDefaultRes, error) {
	return oaSchoolDefaultRes{}, nil
}

// TestGenerateOpenAPI_ValueTypeDefaultInNestedStruct 验证：
// 值嵌套 struct（如 School 值类型嵌入 Req）中，值类型字段的 default 在注册阶段被填充 → 文档必须展示。
// 指针类型字段的 default 始终展示（请求阶段 fill nil 指针）。
func TestGenerateOpenAPI_ValueTypeDefaultInNestedStruct(t *testing.T) {
	r := NewRouter()
	r.POST("/school-default", oaSchoolDefaultHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "School Default Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	// ---- 顶层 Req 中 Nickname（string 值类型）应有 default ----
	reqSchema, ok := schemas["oaSchoolDefaultReq"]
	if !ok {
		t.Fatalf("oaSchoolDefaultReq schema missing")
	}
	reqObj := reqSchema.(map[string]any)
	reqProps := reqObj["properties"].(map[string]any)

	nicknameField := reqProps["nickname"].(map[string]any)
	if nicknameField["default"] != "无情剑客" {
		t.Errorf("oaSchoolDefaultReq.nickname.default = %v, want 无情剑客", nicknameField["default"])
	}

	// ---- 嵌套值类型 oaSchoolWithDefault ----
	schoolSchema, ok := schemas["oaSchoolWithDefault"]
	if !ok {
		t.Fatalf("oaSchoolWithDefault schema missing")
	}
	schoolObj := schoolSchema.(map[string]any)
	schoolProps := schoolObj["properties"].(map[string]any)

	// Name: string 值类型，注册阶段填充，文档必须展示 default
	nameField := schoolProps["name"].(map[string]any)
	if nameField["type"] != "string" {
		t.Errorf("oaSchoolWithDefault.name.type = %v, want string", nameField["type"])
	}
	if nameField["default"] != "巡天大学" {
		t.Errorf("oaSchoolWithDefault.name.default = %v, want 巡天大学", nameField["default"])
	}
	if nameField["description"] != "学校名称" {
		t.Errorf("oaSchoolWithDefault.name.description = %v, want 学校名称", nameField["description"])
	}

	// Address: *string 指针类型，两个阶段都可能填充，文档必须展示 default
	addrField := schoolProps["address"].(map[string]any)
	if addrField["type"] != "string" {
		t.Errorf("oaSchoolWithDefault.address.type = %v, want string", addrField["type"])
	}
	if addrField["default"] != "银河系" {
		t.Errorf("oaSchoolWithDefault.address.default = %v, want 银河系", addrField["default"])
	}
	if addrField["description"] != "学校地址" {
		t.Errorf("oaSchoolWithDefault.address.description = %v, want 学校地址", addrField["description"])
	}

	// required: 两个字段都有 default → 都不进入 required
	schoolRequired := schoolObj["required"]
	if schoolRequired != nil {
		t.Errorf("oaSchoolWithDefault.required = %v, want nil (both fields have default)", schoolRequired)
	}

	// ---- 可序列化 ----
	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// ---- 指针嵌套结构体中值类型 default 不应展示 ----

type oaCompanyWithDefault struct {
	Phone string  `json:"phone" default:"135xxxx1234" description:"公司电话"`
	Email *string `json:"email" default:"buexplain@qq.com" description:"公司邮箱"`
}

type oaPtrNestedDefaultReq struct {
	OpenAPIMeta `tags:"PtrNestedDefault" summary:"测试指针嵌套default展示"`
	Nickname    string                `json:"nickname" default:"无情剑客" description:"昵称"`
	School      oaSchoolWithDefault   `json:"school" nonzero:"true" description:"就读的学校信息"`
	Company     *oaCompanyWithDefault `json:"company" description:"供职的公司信息"`
}

type oaPtrNestedDefaultRes struct {
	OK bool `json:"ok"`
}

func oaPtrNestedDefaultHandler(_ context.Context, _ oaPtrNestedDefaultReq) (oaPtrNestedDefaultRes, error) {
	return oaPtrNestedDefaultRes{}, nil
}

// TestGenerateOpenAPI_PtrNestedValueTypeDefault 验证：
// 值类型字段（如 Phone string）嵌套在指针结构体（*Company）中时，
// 注册阶段 Company 为 nil 无法到达，请求阶段值类型被跳过 → default 实际不生效 → 文档不应展示。
// 指针类型字段（如 Email *string）请求阶段可 fill nil → 文档应展示。
func TestGenerateOpenAPI_PtrNestedValueTypeDefault(t *testing.T) {
	r := NewRouter()
	r.POST("/ptr-nested-default", oaPtrNestedDefaultHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Ptr Nested Default Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	// ---- 值嵌套 struct（School）→ 值类型 default 应展示 ----
	schoolSchema, ok := schemas["oaSchoolWithDefault"]
	if !ok {
		t.Fatalf("oaSchoolWithDefault schema missing")
	}
	schoolObj := schoolSchema.(map[string]any)
	schoolProps := schoolObj["properties"].(map[string]any)

	// Name: string 值类型，值嵌套到达 → 应展示 default
	if _, ok := schoolProps["name"].(map[string]any)["default"]; !ok {
		t.Errorf("oaSchoolWithDefault.name.default missing (值嵌套，注册阶段已填充)")
	}

	// ---- 指针嵌套 struct（Company）→ 值类型 default 不应展示 ----
	companySchema, ok := schemas["oaCompanyWithDefault"]
	if !ok {
		t.Fatalf("oaCompanyWithDefault schema missing")
	}
	companyObj := companySchema.(map[string]any)
	companyProps := companyObj["properties"].(map[string]any)

	// Phone: string 值类型，仅指针嵌套到达 → 不应展示 default（两阶段都不会填）
	phoneField := companyProps["phone"].(map[string]any)
	if phoneField["type"] != "string" {
		t.Errorf("oaCompanyWithDefault.phone.type = %v, want string", phoneField["type"])
	}
	if phoneField["description"] != "公司电话" {
		t.Errorf("oaCompanyWithDefault.phone.description = %v, want 公司电话", phoneField["description"])
	}
	if _, hasDefault := phoneField["default"]; hasDefault {
		t.Errorf("oaCompanyWithDefault.phone.default = %v, want no default (值类型在指针嵌套下不可靠)", phoneField["default"])
	}

	// Email: *string 指针类型 → 请求阶段 fill nil → 应展示 default
	emailField := companyProps["email"].(map[string]any)
	if emailField["type"] != "string" {
		t.Errorf("oaCompanyWithDefault.email.type = %v, want string", emailField["type"])
	}
	if emailField["default"] != "buexplain@qq.com" {
		t.Errorf("oaCompanyWithDefault.email.default = %v, want buexplain@qq.com", emailField["default"])
	}
	if emailField["description"] != "公司邮箱" {
		t.Errorf("oaCompanyWithDefault.email.description = %v, want 公司邮箱", emailField["description"])
	}

	// ---- 可序列化 ----
	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// TestGenerateOpenAPI_RequiredUsesSupportedDefault 验证 Req 与 Res 的 required 均依据有效 hasDefault：
// 不支持 default 的 time.Time 仍为 required，支持 default 的 int 不进入 required。
func TestGenerateOpenAPI_RequiredUsesSupportedDefault(t *testing.T) {
	type requiredContractReq struct {
		When time.Time `json:"when" nonzero:"true" default:"invalid"`
		Page int       `json:"page" nonzero:"true" default:"1"`
	}
	type requiredContractRes struct {
		When time.Time `json:"when" nonzero:"true" default:"invalid"`
		Page int       `json:"page" nonzero:"true" default:"1"`
	}

	router := NewRouter()
	router.POST("/required-contract", func(context.Context, requiredContractReq) (requiredContractRes, error) {
		return requiredContractRes{}, nil
	})
	doc := GenerateOpenAPI(router, OpenAPIInfo{Title: "required", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)

	// 请求角色：time.Time 的 default 不受支持 → 仍按 nonzero 推断 required
	reqSchema := schemas["requiredContractReq"].(map[string]any)
	if required := reqSchema["required"]; !reflect.DeepEqual(required, []any{"when"}) {
		t.Fatalf("requiredContractReq.required = %v, want [when]", required)
	}
	// 响应角色：不读 nonzero/default，故不输出 required
	resSchema := schemas["requiredContractResResponse"].(map[string]any)
	if required, has := resSchema["required"]; has {
		t.Fatalf("响应 schema 不应输出 required，实际: %v", required)
	}
}

// TestGenerateOpenAPI_RequestBodyRequired 验证 requestBody.required 按省略 body 后的内建 nonzero 结果推导：
// 全可选与有效 default 为 false，缺少必填字段为 true，path 必填字段和 KeepRawBody 不强制 body。
func TestGenerateOpenAPI_RequestBodyRequired(t *testing.T) {
	type optionalReq struct {
		Name string `json:"name"`
	}
	type requiredReq struct {
		Name string `json:"name" nonzero:"true"`
	}
	type defaultedReq struct {
		Page int `json:"page" nonzero:"true" default:"1"`
	}
	type pathReq struct {
		ID   string `json:"id" nonzero:"true"`
		Note string `json:"note"`
	}
	type rawReq struct {
		KeepRawBody
		Sig string `json:"sig" nonzero:"true"`
	}
	type bodyRes struct{}

	router := NewRouter()
	router.POST("/optional", func(context.Context, optionalReq) (bodyRes, error) { return bodyRes{}, nil })
	router.POST("/required", func(context.Context, requiredReq) (bodyRes, error) { return bodyRes{}, nil })
	router.POST("/defaulted", func(context.Context, defaultedReq) (bodyRes, error) { return bodyRes{}, nil })
	router.POST("/path/{id}", func(context.Context, pathReq) (bodyRes, error) { return bodyRes{}, nil })
	router.POST("/raw", func(context.Context, rawReq) (bodyRes, error) { return bodyRes{}, nil })

	doc := GenerateOpenAPI(router, OpenAPIInfo{Title: "body", Version: "1"})
	paths := doc["paths"].(map[string]any)
	cases := []struct {
		path string
		want bool
	}{
		{path: "/optional", want: false},
		{path: "/required", want: true},
		{path: "/defaulted", want: false},
		{path: "/path/{id}", want: false},
		{path: "/raw", want: false},
	}
	for _, tc := range cases {
		body := paths[tc.path].(map[string]any)["post"].(map[string]any)["requestBody"].(map[string]any)
		got, _ := body["required"].(bool)
		if got != tc.want {
			t.Errorf("%s requestBody.required = %v, want %v", tc.path, got, tc.want)
		}
	}
}

// ======== P0 补充测试 ========

// ---- 自定义 ResponseWrapper ----

// oaCustomResponse 自定义响应包装结构：通过 any 字段占位 data
type oaCustomResponse struct {
	Result  any    `json:"result"`
	ErrCode int    `json:"errCode"`
	ErrMsg  string `json:"errMsg"`
	TraceID string `json:"traceId"`
}

type oaWrapperReq struct {
	OpenAPIMeta `tags:"Wrapper" summary:"测试自定义包装"`
	Name        string `json:"name" nonzero:"true"`
}

type oaWrapperRes struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

func oaWrapperHandler(_ context.Context, _ oaWrapperReq) (oaWrapperRes, error) {
	return oaWrapperRes{}, nil
}

// TestGenerateOpenAPI_CustomResponseWrapper 验证自定义 ResponseWrapper 生效：
// any 字段替换为 Res schema，其他字段正常生成
func TestGenerateOpenAPI_CustomResponseWrapper(t *testing.T) {
	r := NewRouter()
	r.POST("/wrapper", oaWrapperHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{
		Title:           "Wrapper Test",
		Version:         "1.0.0",
		ResponseWrapper: oaCustomResponse{},
	})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	// Response_oaWrapperRes 包装层应存在
	wrapSchema, ok := schemas["Response_oaWrapperRes"]
	if !ok {
		t.Fatalf("Response_oaWrapperRes schema missing")
	}
	wrapObj := wrapSchema.(map[string]any)
	wrapProps := wrapObj["properties"].(map[string]any)

	// result 字段（any 占位符）应引用响应角色 schema（<Type>Response）
	resultField := wrapProps["result"].(map[string]any)
	if ref, ok := resultField["$ref"]; !ok || ref != "#/components/schemas/oaWrapperResResponse" {
		t.Errorf("result.$ref = %v, want #/components/schemas/oaWrapperResResponse", resultField)
	}

	// errCode 应为 integer
	errCodeField := wrapProps["errCode"].(map[string]any)
	if errCodeField["type"] != "integer" {
		t.Errorf("errCode.type = %v, want integer", errCodeField["type"])
	}

	// errMsg 应为 string
	errMsgField := wrapProps["errMsg"].(map[string]any)
	if errMsgField["type"] != "string" {
		t.Errorf("errMsg.type = %v, want string", errMsgField["type"])
	}

	// traceId 应为 string
	traceField := wrapProps["traceId"].(map[string]any)
	if traceField["type"] != "string" {
		t.Errorf("traceId.type = %v, want string", traceField["type"])
	}

	// 不应包含默认的 data/code/message
	if _, ok := wrapProps["data"]; ok {
		t.Errorf("custom wrapper should not have default 'data' field")
	}
	if _, ok := wrapProps["code"]; ok {
		t.Errorf("custom wrapper should not have default 'code' field")
	}

	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// ---- 文件上传 multipart/form-data ----

type oaFileUploadReq struct {
	OpenAPIMeta `tags:"Upload" summary:"单文件上传"`
	Title       string                `json:"title" nonzero:"true"`
	File        *multipart.FileHeader `json:"file"`
}

type oaFileUploadRes struct {
	OK bool `json:"ok"`
}

func oaFileUploadHandler(_ context.Context, _ oaFileUploadReq) (oaFileUploadRes, error) {
	return oaFileUploadRes{}, nil
}

type oaMultiFileReq struct {
	OpenAPIMeta `tags:"Upload" summary:"多文件上传"`
	Title       string                  `json:"title"`
	Files       []*multipart.FileHeader `json:"files"`
}

type oaMultiFileRes struct {
	OK bool `json:"ok"`
}

func oaMultiFileHandler(_ context.Context, _ oaMultiFileReq) (oaMultiFileRes, error) {
	return oaMultiFileRes{}, nil
}

// TestGenerateOpenAPI_FileUpload 验证含文件字段时 requestBody content-type 为 multipart/form-data
func TestGenerateOpenAPI_FileUpload(t *testing.T) {
	r := NewRouter()
	r.POST("/upload", oaFileUploadHandler)
	r.POST("/multi-upload", oaMultiFileHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "File Test", Version: "1.0.0"})

	paths := doc["paths"].(map[string]any)

	// 单文件上传
	uploadItem := paths["/upload"].(map[string]any)
	post := uploadItem["post"].(map[string]any)
	reqBody := post["requestBody"].(map[string]any)
	content := reqBody["content"].(map[string]any)
	if _, ok := content["multipart/form-data"]; !ok {
		t.Errorf("/upload: expected multipart/form-data, got keys: %v", content)
	}
	if _, ok := content["application/json"]; ok {
		t.Errorf("/upload: should NOT have application/json when file field present")
	}

	// 多文件上传
	multiItem := paths["/multi-upload"].(map[string]any)
	mPost := multiItem["post"].(map[string]any)
	mReqBody := mPost["requestBody"].(map[string]any)
	mContent := mReqBody["content"].(map[string]any)
	if _, ok := mContent["multipart/form-data"]; !ok {
		t.Errorf("/multi-upload: expected multipart/form-data")
	}

	// 验证 schema 中 file 字段为 {type:string, format:binary}
	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)
	uploadSchema := schemas["oaFileUploadReq"].(map[string]any)
	uploadProps := uploadSchema["properties"].(map[string]any)
	fileField := uploadProps["file"].(map[string]any)
	if fileField["type"] != "string" || fileField["format"] != "binary" {
		t.Errorf("file schema = %v, want {type:string, format:binary}", fileField)
	}

	// 多文件字段为 {type:array, items:{type:string, format:binary}}
	multiSchema := schemas["oaMultiFileReq"].(map[string]any)
	multiProps := multiSchema["properties"].(map[string]any)
	filesField := multiProps["files"].(map[string]any)
	if filesField["type"] != "array" {
		t.Errorf("files.type = %v, want array", filesField["type"])
	}
	filesItems := filesField["items"].(map[string]any)
	if filesItems["type"] != "string" || filesItems["format"] != "binary" {
		t.Errorf("files.items = %v, want {type:string, format:binary}", filesItems)
	}

	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// ---- time.Time 字段 schema ----

type oaTimeReq struct {
	OpenAPIMeta `tags:"Time" summary:"时间字段测试"`
	CreatedAt   time.Time `json:"createdAt" description:"创建时间"`
	UnixTS      time.Time `json:"unixTs" time_format:"unix" description:"Unix时间戳"`
	MilliTS     time.Time `json:"milliTs" time_format:"unixmilli" description:"毫秒时间戳"`
	CustomFmt   time.Time `json:"customFmt" time_format:"2006-01-02" description:"自定义格式"`
}

type oaTimeRes struct {
	OK bool `json:"ok"`
}

func oaTimeHandler(_ context.Context, _ oaTimeReq) (oaTimeRes, error) {
	return oaTimeRes{}, nil
}

// TestGenerateOpenAPI_TimeField 验证 JSON 请求体中的 time.Time 字段：
// time_format 只对表单绑定生效，JSON body 由 encoding/json 处理，恒为 date-time。
func TestGenerateOpenAPI_TimeField(t *testing.T) {
	r := NewRouter()
	r.POST("/time", oaTimeHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Time Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)
	timeSchema := schemas["oaTimeReq"].(map[string]any)
	props := timeSchema["properties"].(map[string]any)

	// createdAt: 无 time_format → string + date-time
	createdField := props["createdAt"].(map[string]any)
	if createdField["type"] != "string" {
		t.Errorf("createdAt.type = %v, want string", createdField["type"])
	}
	if createdField["format"] != "date-time" {
		t.Errorf("createdAt.format = %v, want date-time", createdField["format"])
	}
	if createdField["description"] != "创建时间" {
		t.Errorf("createdAt.description = %v, want 创建时间", createdField["description"])
	}

	// JSON body 中 time_format 不参与：unixTs/milliTs/customFmt 均应为 date-time。
	for _, name := range []string{"unixTs", "milliTs", "customFmt"} {
		field := props[name].(map[string]any)
		if field["type"] != "string" || field["format"] != "date-time" {
			t.Errorf("JSON body 的 %s 应为 date-time: got %v", name, field)
		}
	}

	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// TestGenerateOpenAPI_TimeFieldQuery 验证 query 参数中的 time_format 仍然生效：
// unix* 映射为 integer，其他/未设置映射为 date-time。
func TestGenerateOpenAPI_TimeFieldQuery(t *testing.T) {
	r := NewRouter()
	r.GET("/time", oaTimeHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Time Query", Version: "1.0.0"})
	op := doc["paths"].(map[string]any)["/time"].(map[string]any)["get"].(map[string]any)
	params := map[string]map[string]any{}
	for _, p := range op["parameters"].([]any) {
		pm := p.(map[string]any)
		params[pm["name"].(string)] = pm["schema"].(map[string]any)
	}

	if got := params["unixTs"]; got["type"] != "integer" || got["format"] != "int64" {
		t.Errorf("query unixTs = %v, want integer/int64", got)
	}
	if got := params["milliTs"]; got["type"] != "integer" || got["format"] != "int64" {
		t.Errorf("query milliTs = %v, want integer/int64", got)
	}
	for _, name := range []string{"createdAt", "customFmt"} {
		got := params[name]
		if got["type"] != "string" || got["format"] != "date-time" {
			t.Errorf("query %s = %v, want date-time", name, got)
		}
	}
}

// ---- map 类型 additionalProperties ----

type oaMapReq struct {
	OpenAPIMeta `tags:"Map" summary:"Map类型测试"`
	Name        string            `json:"name" nonzero:"true"`
	Attrs       map[string]string `json:"attrs" description:"属性集合"`
	Scores      map[string]int    `json:"scores"`
	Codes       map[int]string    `json:"codes" description:"状态码映射"`
}

type oaMapRes struct {
	OK bool `json:"ok"`
}

func oaMapHandler(_ context.Context, _ oaMapReq) (oaMapRes, error) {
	return oaMapRes{}, nil
}

// TestGenerateOpenAPI_MapType 验证 map 类型生成 additionalProperties schema
func TestGenerateOpenAPI_MapType(t *testing.T) {
	r := NewRouter()
	r.POST("/map", oaMapHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Map Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)
	mapSchema := schemas["oaMapReq"].(map[string]any)
	props := mapSchema["properties"].(map[string]any)

	// attrs: map[string]string → {type:object, additionalProperties:{type:string}}
	attrsField := props["attrs"].(map[string]any)
	if attrsField["type"] != "object" {
		t.Errorf("attrs.type = %v, want object", attrsField["type"])
	}
	attrsAP := attrsField["additionalProperties"].(map[string]any)
	if attrsAP["type"] != "string" {
		t.Errorf("attrs.additionalProperties.type = %v, want string", attrsAP["type"])
	}
	if attrsField["description"] != "属性集合" {
		t.Errorf("attrs.description = %v, want 属性集合", attrsField["description"])
	}

	// scores: map[string]int → {type:object, additionalProperties:{type:integer}}
	scoresField := props["scores"].(map[string]any)
	if scoresField["type"] != "object" {
		t.Errorf("scores.type = %v, want object", scoresField["type"])
	}
	scoresAP := scoresField["additionalProperties"].(map[string]any)
	if scoresAP["type"] != "integer" {
		t.Errorf("scores.additionalProperties.type = %v, want integer", scoresAP["type"])
	}

	// codes: map[int]string → 非 string key，description 中应包含 key type 信息
	codesField := props["codes"].(map[string]any)
	if codesField["type"] != "object" {
		t.Errorf("codes.type = %v, want object", codesField["type"])
	}
	codesAP := codesField["additionalProperties"].(map[string]any)
	if codesAP["type"] != "string" {
		t.Errorf("codes.additionalProperties.type = %v, want string", codesAP["type"])
	}
	// description 应包含 key type 注解
	codesDesc, _ := codesField["description"].(string)
	if codesDesc == "" {
		t.Errorf("codes.description should contain key type info, got empty")
	}

	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// ======== P1 补充测试 ========

// TestGenerateOpenAPI_InfoServersAndDescription 验证 Servers 和 Description 字段正确生成
func TestGenerateOpenAPI_InfoServersAndDescription(t *testing.T) {
	r := NewRouter()
	r.GET("/ping", func(_ context.Context, _ struct{}) (struct{}, error) { return struct{}{}, nil })

	doc := GenerateOpenAPI(r, OpenAPIInfo{
		Title:       "Server Test",
		Version:     "2.0.0",
		Description: "测试描述",
		Servers: []OpenAPIServer{
			{URL: "https://api.example.com", Description: "生产环境"},
			{URL: "http://localhost:8080"},
		},
	})

	// info.description
	infoMap := doc["info"].(map[string]any)
	if infoMap["description"] != "测试描述" {
		t.Errorf("info.description = %v, want 测试描述", infoMap["description"])
	}
	if infoMap["title"] != "Server Test" {
		t.Errorf("info.title = %v, want Server Test", infoMap["title"])
	}
	if infoMap["version"] != "2.0.0" {
		t.Errorf("info.version = %v, want 2.0.0", infoMap["version"])
	}

	// servers
	servers, ok := doc["servers"].([]any)
	if !ok || len(servers) != 2 {
		t.Fatalf("servers = %v, want 2 entries", doc["servers"])
	}
	sv0 := servers[0].(map[string]any)
	if sv0["url"] != "https://api.example.com" {
		t.Errorf("servers[0].url = %v, want https://api.example.com", sv0["url"])
	}
	if sv0["description"] != "生产环境" {
		t.Errorf("servers[0].description = %v, want 生产环境", sv0["description"])
	}
	sv1 := servers[1].(map[string]any)
	if sv1["url"] != "http://localhost:8080" {
		t.Errorf("servers[1].url = %v, want http://localhost:8080", sv1["url"])
	}
	// 无 description 时不应包含该字段
	if _, hasDesc := sv1["description"]; hasDesc {
		t.Errorf("servers[1] should not have description")
	}
}

// TestGenerateOpenAPI_DeleteHeadQueryParams 验证 DELETE/HEAD 与 GET 一样使用 query 参数
func TestGenerateOpenAPI_DeleteHeadQueryParams(t *testing.T) {
	type dhReq struct {
		ID   int    `json:"id" nonzero:"true"`
		Name string `json:"name"`
	}
	type dhRes struct {
		OK bool `json:"ok"`
	}
	handler := func(_ context.Context, _ dhReq) (dhRes, error) { return dhRes{}, nil }

	r := NewRouter()
	r.DELETE("/item", handler)
	r.HEAD("/item", handler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "DH Test", Version: "1.0.0"})

	paths := doc["paths"].(map[string]any)
	itemPath := paths["/item"].(map[string]any)

	for _, method := range []string{"delete", "head"} {
		op, ok := itemPath[method].(map[string]any)
		if !ok {
			t.Fatalf("%s operation missing", method)
		}
		params, ok := op["parameters"].([]any)
		if !ok || len(params) == 0 {
			t.Fatalf("%s: parameters missing or empty", method)
		}
		// 应有 query 参数，无 requestBody
		if _, hasBody := op["requestBody"]; hasBody {
			t.Errorf("%s: should not have requestBody", method)
		}
		// id 应为 required
		foundID := false
		for _, p := range params {
			pm := p.(map[string]any)
			if pm["name"] == "id" {
				foundID = true
				if pm["required"] != true {
					t.Errorf("%s: id should be required", method)
				}
				if pm["in"] != "query" {
					t.Errorf("%s: id.in = %v, want query", method, pm["in"])
				}
			}
		}
		if !foundID {
			t.Errorf("%s: id parameter not found", method)
		}
	}
}

// TestGenerateOpenAPI_ScalarTypeFormats 验证标量类型的 format 正确性
func TestGenerateOpenAPI_ScalarTypeFormats(t *testing.T) {
	type scalarReq struct {
		OpenAPIMeta `tags:"Scalar" summary:"标量类型"`
		Age         int     `json:"age"`
		Score       float64 `json:"score"`
		Ratio       float32 `json:"ratio"`
		Count       uint    `json:"count"`
		Small       int32   `json:"small"`
		Tiny        int8    `json:"tiny"`
		Big         uint64  `json:"big"`
		Flag        bool    `json:"flag"`
	}
	type scalarRes struct {
		OK bool `json:"ok"`
	}

	r := NewRouter()
	r.POST("/scalar", func(_ context.Context, _ scalarReq) (scalarRes, error) { return scalarRes{}, nil })

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Scalar Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)
	sSchema := schemas["scalarReq"].(map[string]any)
	props := sSchema["properties"].(map[string]any)

	cases := []struct {
		name   string
		wantT  string
		wantF  string
		wantMn any // minimum 字段，仅 uint 类型有
	}{
		{"age", "integer", "int64", nil},
		{"score", "number", "double", nil},
		{"ratio", "number", "float", nil},
		{"count", "integer", "int64", 0},
		{"small", "integer", "int32", nil},
		{"tiny", "integer", "int32", nil},
		{"big", "integer", "int64", 0},
		{"flag", "boolean", "", nil},
	}
	for _, c := range cases {
		f := props[c.name].(map[string]any)
		if f["type"] != c.wantT {
			t.Errorf("%s.type = %v, want %v", c.name, f["type"], c.wantT)
		}
		if c.wantF != "" && f["format"] != c.wantF {
			t.Errorf("%s.format = %v, want %v", c.name, f["format"], c.wantF)
		}
		if c.wantMn != nil {
			if f["minimum"] != c.wantMn {
				t.Errorf("%s.minimum = %v, want %v", c.name, f["minimum"], c.wantMn)
			}
		}
	}
}

// TestGenerateOpenAPI_ShortFuncNameFallback 验证无 OpenAPIMeta 时使用函数名作为 summary
func TestGenerateOpenAPI_ShortFuncNameFallback(t *testing.T) {
	r := NewRouter()
	// oaList 没有嵌入 OpenAPIMeta，应使用函数名作为 summary
	r.GET("/list", oaList)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "FuncName Test", Version: "1.0.0"})

	paths := doc["paths"].(map[string]any)
	listItem := paths["/list"].(map[string]any)
	get := listItem["get"].(map[string]any)

	summary, ok := get["summary"].(string)
	if !ok || summary == "" {
		t.Fatalf("summary missing for handler without OpenAPIMeta")
	}
	// shortFuncName 会取函数名最后一段（去除包前缀和 -fm 后缀）
	if summary != "oaList" {
		t.Errorf("summary = %q, want 'oaList'", summary)
	}
}

// TestGenerateOpenAPI_MultiLayerContainerDefault 验证多层容器中指针字段的 default 不展示
func TestGenerateOpenAPI_MultiLayerContainerDefault(t *testing.T) {
	// 定义仅在多层容器中使用的结构体
	type MultiLayerItem struct {
		Name     string `json:"name" nonzero:"true" description:"深度名字"`
		IsActive *bool  `json:"isActive" default:"true" description:"是否激活"`
	}

	type MultiLayerReq struct {
		OpenAPIMeta `tags:"MultiLayer" summary:"多层容器测试"`
		// 多层容器：指针字段 default 不应展示
		DeepMap map[string][]MultiLayerItem `json:"deepMap" description:"多层容器"`
	}
	type MultiLayerRes struct {
		OK bool `json:"ok"`
	}

	handler := func(_ context.Context, _ MultiLayerReq) (MultiLayerRes, error) {
		return MultiLayerRes{}, nil
	}

	r := NewRouter()
	r.POST("/multi", handler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "MultiLayer Test", Version: "1.0.0"})

	// 获取多层容器中的 MultiLayerItem 的 Unvalidated 变体
	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)
	if _, ok := schemas["MultiLayerItem"]; ok {
		t.Fatalf("仅经多层容器到达的类型不应生成普通 required schema")
	}
	itemSchema, ok := schemas["MultiLayerItemUnvalidated"]
	if !ok {
		t.Fatalf("MultiLayerItemUnvalidated schema missing from components/schemas")
	}
	itemObj := itemSchema.(map[string]any)
	props := itemObj["properties"].(map[string]any)

	// 验证 isActive 字段
	isActiveField := props["isActive"].(map[string]any)

	// description 应始终展示
	if isActiveField["description"] != "是否激活" {
		t.Errorf("isActive.description = %v, want 是否激活", isActiveField["description"])
	}

	// default 不应展示（因为 MultiLayerItem 仅在多层容器中，框架知道 default 无法生效）
	if _, hasDefault := isActiveField["default"]; hasDefault {
		t.Errorf("isActive should NOT have default in multi-layer container, but got: %v", isActiveField["default"])
	}

	// 多层容器运行时不做 nonzero 校验，schema 也不得输出 required
	if _, hasRequired := itemObj["required"]; hasRequired {
		t.Fatalf("MultiLayerItemUnvalidated 不应输出 required，实际 %v", itemObj["required"])
	}
}

// TestGenerateOpenAPI_RequiredMatchesRuntimeContainerDepth 锁定 CR-21 方案 B：
// 单层容器元素使用带 required 的普通 schema；仅多层容器可达的同一类型使用
// Unvalidated 变体且不输出 required；同一类型同时出现在两类路径时两份 schema 并存。
func TestGenerateOpenAPI_RequiredMatchesRuntimeContainerDepth(t *testing.T) {
	type DepthItem struct {
		Name  string  `json:"name" nonzero:"true"`
		Label *string `json:"label"`
	}
	type DepthReq struct {
		Items    []DepthItem            `json:"items"`
		ByID     map[string]DepthItem   `json:"byID"`
		DeepMap  map[string][]DepthItem `json:"deepMap"`
		DeepList [][]DepthItem          `json:"deepList"`
	}
	type DepthRes struct {
		OK bool `json:"ok"`
	}

	router := NewRouter()
	router.POST("/depth", func(_ context.Context, _ DepthReq) (DepthRes, error) {
		return DepthRes{OK: true}, nil
	})
	doc := GenerateOpenAPI(router, OpenAPIInfo{Title: "Depth Required", Version: "1.0.0"})
	loadGeneratedOpenAPI(t, doc)

	schemas := oaMapAt(t, doc, "components", "schemas")
	normal := oaMapAt(t, schemas, "DepthItem")
	if required, ok := normal["required"].([]any); !ok || len(required) != 1 || required[0] != "name" {
		t.Fatalf("DepthItem.required = %v, want [name]", normal["required"])
	}
	unvalidated := oaMapAt(t, schemas, "DepthItemUnvalidated")
	if _, has := unvalidated["required"]; has {
		t.Fatalf("DepthItemUnvalidated 不应输出 required，实际 %v", unvalidated["required"])
	}

	refName := func(schema map[string]any) string {
		t.Helper()
		ref, ok := schema["$ref"].(string)
		if !ok {
			t.Fatalf("expected $ref, got %v", schema)
		}
		return strings.TrimPrefix(ref, "#/components/schemas/")
	}

	singleSlice := oaMapAt(t, schemas, "DepthReq", "properties", "items", "items")
	if got := refName(singleSlice); got != "DepthItem" {
		t.Fatalf("单层切片元素 ref = %q, want DepthItem", got)
	}
	singleMap := oaMapAt(t, schemas, "DepthReq", "properties", "byID", "additionalProperties")
	if got := refName(singleMap); got != "DepthItem" {
		t.Fatalf("单层 map value ref = %q, want DepthItem", got)
	}
	deepMap := oaMapAt(t, schemas, "DepthReq", "properties", "deepMap", "additionalProperties", "items")
	if got := refName(deepMap); got != "DepthItemUnvalidated" {
		t.Fatalf("map→slice 元素 ref = %q, want DepthItemUnvalidated", got)
	}
	deepList := oaMapAt(t, schemas, "DepthReq", "properties", "deepList", "items", "items")
	if got := refName(deepList); got != "DepthItemUnvalidated" {
		t.Fatalf("slice→slice 元素 ref = %q, want DepthItemUnvalidated", got)
	}
}

// TestGenerateOpenAPI_HasRuntimeNonzeroCyclesAndNestedContainers 锁死 hasRuntimeNonzero
// 的防环、嵌套 struct 递归与容器深度截断：自引用且自身无运行时可达 nonzero 的类型
// 与普通变体等价而复用基础名；嵌套 struct / 多层容器元素内存在 nonzero 时生成
// Unvalidated 变体（不输出 required），与单层容器路径的普通变体并存。
// 用 kin-openapi 校验生成文档，避免只断言名称而忽略结构合法性。
func TestGenerateOpenAPI_HasRuntimeNonzeroCyclesAndNestedContainers(t *testing.T) {
	type oaRuntimeNestedInner struct {
		Deep map[string][]string `json:"deep"` // 触发 containerDepth>=1 截断
		Name string              `json:"name" nonzero:"true"`
	}
	type oaRuntimeNestedHolder struct {
		Inner oaRuntimeNestedInner `json:"inner"` // 触发嵌套 struct 递归
	}
	type oaRuntimeNonzeroLeaf struct {
		Name string `json:"name" nonzero:"true"`
	}
	type oaRuntimeDeepOnly struct {
		Deep map[string][]oaRuntimeNonzeroLeaf `json:"deep"` // 两层容器后才出现 nonzero
	}
	type oaRuntimeCyclic struct {
		Self *oaRuntimeCyclic  `json:"self"`
		Kids []oaRuntimeCyclic `json:"kids"`
		Tag  string            `json:"tag"`
	}
	type oaRuntimeReq struct {
		Single   []oaRuntimeNestedInner             `json:"single"`
		Hold     map[string][]oaRuntimeNestedHolder `json:"hold"`
		Deep     [][]oaRuntimeNestedInner           `json:"deep"`
		DeepOnly [][]oaRuntimeDeepOnly              `json:"deepOnly"`
		Cycle    [][]oaRuntimeCyclic                `json:"cycle"`
	}
	type oaRuntimeRes struct {
		OK bool `json:"ok"`
	}

	router := NewRouter()
	router.POST("/runtime-nonzero", func(_ context.Context, _ oaRuntimeReq) (oaRuntimeRes, error) {
		return oaRuntimeRes{OK: true}, nil
	})
	doc := GenerateOpenAPI(router, OpenAPIInfo{Title: "Runtime Nonzero", Version: "1.0.0"})
	loadGeneratedOpenAPI(t, doc)
	schemas := oaMapAt(t, doc, "components", "schemas")

	// hasRuntimeNonzero 返回 false（自引用防环截断后无 nonzero）→ 与普通变体等价，复用基础名
	cyclic := oaMapAt(t, schemas, "oaRuntimeCyclic")
	if _, has := cyclic["required"]; has {
		t.Fatalf("oaRuntimeCyclic 不应输出 required，实际 %v", cyclic["required"])
	}
	if _, has := schemas["oaRuntimeCyclicUnvalidated"]; has {
		t.Fatal("无运行时可达 nonzero 的自引用类型不应生成 Unvalidated 变体")
	}

	// hasRuntimeNonzero 返回 true（穿透容器深度截断后遇到 nonzero）→ 生成 Unvalidated 变体且不输出 required
	innerUnvalidated := oaMapAt(t, schemas, "oaRuntimeNestedInnerUnvalidated")
	if _, has := innerUnvalidated["required"]; has {
		t.Fatalf("oaRuntimeNestedInnerUnvalidated 不应输出 required，实际 %v", innerUnvalidated["required"])
	}
	// 单层容器路径仍生成带 required 的普通变体，作为对照锁死两份 schema 差异
	innerValidated := oaMapAt(t, schemas, "oaRuntimeNestedInner")
	if req, ok := innerValidated["required"].([]any); !ok || len(req) != 1 || req[0] != "name" {
		t.Fatalf("oaRuntimeNestedInner.required = %v, want [name]", innerValidated["required"])
	}
	// 嵌套 struct 递归命中 nonzero → 生成 Unvalidated 变体
	holderUnvalidated := oaMapAt(t, schemas, "oaRuntimeNestedHolderUnvalidated")
	if _, has := holderUnvalidated["required"]; has {
		t.Fatalf("oaRuntimeNestedHolderUnvalidated 不应输出 required，实际 %v", holderUnvalidated["required"])
	}
	// 两层容器之后的 nonzero 不可达，锁死 containerDepth>=1 的截断阈值：
	// 若阈值放宽为 >=2，本类型会错误生成 Unvalidated 变体
	if _, has := schemas["oaRuntimeDeepOnly"]; !has {
		t.Fatal("多层容器后仅有不可达 nonzero 的类型应复用基础名 oaRuntimeDeepOnly")
	}
	if _, has := schemas["oaRuntimeDeepOnlyUnvalidated"]; has {
		t.Fatal("oaRuntimeDeepOnly 不应生成 Unvalidated 变体")
	}
}

// ========== 指针包裹容器 OpenAPI schema 测试 ==========

// oaPtrContainerItem 作为指针包裹容器的元素类型
type oaPtrContainerItem struct {
	Name   string  `json:"name" nonzero:"true" description:"项目名称"`
	Qty    *int    `json:"qty" default:"1" description:"数量"`
	Status *string `json:"status" default:"active" description:"状态"`
}

type oaPtrContainerReq struct {
	OpenAPIMeta `tags:"PtrContainer" summary:"指针包裹容器请求"`
	OrderNo     string                         `json:"orderNo" nonzero:"true"`
	Items       *[]oaPtrContainerItem          `json:"items" nonzero:"true" description:"指针包裹的切片"`
	Extras      *map[string]oaPtrContainerItem `json:"extras" description:"指针包裹的 map"`
}

type oaPtrContainerRes struct {
	OK bool `json:"ok"`
}

func oaPtrContainerHandler(_ context.Context, _ oaPtrContainerReq) (oaPtrContainerRes, error) {
	return oaPtrContainerRes{OK: true}, nil
}

// TestGenerateOpenAPI_PtrWrappedSlice 验证 *[]Struct 在 OpenAPI 文档中生成 nullable array + items $ref
func TestGenerateOpenAPI_PtrWrappedSlice(t *testing.T) {
	r := NewRouter()
	r.POST("/ptr-container", oaPtrContainerHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Ptr Container Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	// oaPtrContainerItem 的独立 schema 必须存在
	if _, ok := schemas["oaPtrContainerItem"]; !ok {
		t.Fatalf("oaPtrContainerItem schema missing from components/schemas")
	}

	// 验证 oaPtrContainerReq 的 items 字段：*[]Struct → nullable array, items $ref
	reqSchema := schemas["oaPtrContainerReq"].(map[string]any)
	reqProps := reqSchema["properties"].(map[string]any)

	itemsField := reqProps["items"].(map[string]any)
	if itemsField["nullable"] != true {
		t.Errorf("items.nullable = %v, want true (pointer-wrapped slice)", itemsField["nullable"])
	}
	if itemsField["type"] != "array" {
		t.Errorf("items.type = %v, want array", itemsField["type"])
	}
	if itemsField["description"] != "指针包裹的切片" {
		t.Errorf("items.description = %v, want 指针包裹的切片", itemsField["description"])
	}
	itemsItems := itemsField["items"].(map[string]any)
	if ref, ok := itemsItems["$ref"]; !ok || ref != "#/components/schemas/oaPtrContainerItem" {
		t.Errorf("items.items.$ref = %v, want #/components/schemas/oaPtrContainerItem", itemsItems)
	}

	// items 标记了 nonzero:"true"，应在 required 中
	reqRequired := reqSchema["required"].([]any)
	foundItems := false
	for _, r := range reqRequired {
		if r == "items" {
			foundItems = true
		}
	}
	if !foundItems {
		t.Errorf("oaPtrContainerReq.required = %v, should contain 'items'", reqRequired)
	}

	// 可序列化
	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// TestGenerateOpenAPI_PtrWrappedMap 验证 *map[K]Struct 在 OpenAPI 文档中生成 nullable object + additionalProperties $ref
func TestGenerateOpenAPI_PtrWrappedMap(t *testing.T) {
	r := NewRouter()
	r.POST("/ptr-container", oaPtrContainerHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Ptr Container Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	reqSchema := schemas["oaPtrContainerReq"].(map[string]any)
	reqProps := reqSchema["properties"].(map[string]any)

	// extras 字段：*map[string]Struct → nullable object, additionalProperties $ref
	extrasField := reqProps["extras"].(map[string]any)
	if extrasField["nullable"] != true {
		t.Errorf("extras.nullable = %v, want true (pointer-wrapped map)", extrasField["nullable"])
	}
	if extrasField["type"] != "object" {
		t.Errorf("extras.type = %v, want object", extrasField["type"])
	}
	if extrasField["description"] != "指针包裹的 map" {
		t.Errorf("extras.description = %v, want 指针包裹的 map", extrasField["description"])
	}
	addProps := extrasField["additionalProperties"].(map[string]any)
	if ref, ok := addProps["$ref"]; !ok || ref != "#/components/schemas/oaPtrContainerItem" {
		t.Errorf("extras.additionalProperties.$ref = %v, want #/components/schemas/oaPtrContainerItem", addProps)
	}

	// extras 未标记 nonzero，不应在 required 中
	reqRequired := reqSchema["required"].([]any)
	for _, r := range reqRequired {
		if r == "extras" {
			t.Errorf("extras should NOT be in required array, got: %v", reqRequired)
		}
	}

	// 可序列化
	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("doc not JSON-serializable: %v", err)
	}
}

// ========== 数组元素 default 展示测试（P2-02 展示侧回归） ==========

// TestGenerateOpenAPI_ArrayElemDefaultShown 验证数组元素内指针字段的 default 在 schema 中展示：
// applyDefaults 支持数组后，展示必须与填充能力一致（P2-02 原 bug 场景：展示 default 但运行时不填充）
func TestGenerateOpenAPI_ArrayElemDefaultShown(t *testing.T) {
	type oaArrayItem struct {
		Name string `json:"name" description:"名字"`
		Qty  *int   `json:"qty" default:"5" description:"数量"`
	}
	type oaArrayReq struct {
		OpenAPIMeta `tags:"ArrayDefault" summary:"数组元素default展示测试"`
		Items       [2]oaArrayItem `json:"items" description:"定长数组"`
	}
	type oaArrayRes struct {
		OK bool `json:"ok"`
	}

	r := NewRouter()
	r.POST("/arr", func(_ context.Context, _ oaArrayReq) (oaArrayRes, error) {
		return oaArrayRes{}, nil
	})

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Array Default Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	// [N]Struct 字段应生成为 array 类型 schema
	reqSchema, ok := schemas["oaArrayReq"]
	if !ok {
		t.Fatalf("oaArrayReq schema missing")
	}
	reqProps := reqSchema.(map[string]any)["properties"].(map[string]any)
	itemsField := reqProps["items"].(map[string]any)
	if itemsField["type"] != "array" {
		t.Fatalf("[N]Struct field should be array type in schema, got %v", itemsField["type"])
	}

	// 元素 schema 的指针字段 default 必须展示（数组可达）
	itemSchema, ok := schemas["oaArrayItem"]
	if !ok {
		t.Fatalf("oaArrayItem schema missing")
	}
	props := itemSchema.(map[string]any)["properties"].(map[string]any)
	qtyField := props["qty"].(map[string]any)
	got, hasDefault := qtyField["default"]
	if !hasDefault {
		t.Fatal("P2-02 regression: array elem ptr default should be shown in schema (applyDefaults supports array)")
	}
	if fmt.Sprintf("%v", got) != "5" {
		t.Fatalf("qty.default = %v, want 5", got)
	}
}

// TestGenerateOpenAPI_MapArrayMultiLayerDefaultHidden 验证 map 值类型为数组时元素 default 不展示：
// applyDefaults 无法穿透 map→array，展示必须与填充能力一致（对照 TestGenerateOpenAPI_MultiLayerContainerDefault 的 map→slice 场景）
func TestGenerateOpenAPI_MapArrayMultiLayerDefaultHidden(t *testing.T) {
	type oaMapArrayItem struct {
		Name string `json:"name" description:"名字"`
		Qty  *int   `json:"qty" default:"5" description:"数量"`
	}
	type oaMapArrayReq struct {
		OpenAPIMeta `tags:"MapArrayDefault" summary:"map值数组边界测试"`
		Deep        map[string][2]oaMapArrayItem `json:"deep" description:"多层容器"`
	}
	type oaMapArrayRes struct {
		OK bool `json:"ok"`
	}

	r := NewRouter()
	r.POST("/maparr", func(_ context.Context, _ oaMapArrayReq) (oaMapArrayRes, error) {
		return oaMapArrayRes{}, nil
	})

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Map Array Default Test", Version: "1.0.0"})

	comps := doc["components"].(map[string]any)
	schemas := comps["schemas"].(map[string]any)

	itemSchema, ok := schemas["oaMapArrayItem"]
	if !ok {
		t.Fatalf("oaMapArrayItem schema missing")
	}
	props := itemSchema.(map[string]any)["properties"].(map[string]any)
	qtyField := props["qty"].(map[string]any)

	// default 不应展示（map→array 不可达）
	if _, hasDefault := qtyField["default"]; hasDefault {
		t.Fatalf("P2-02 boundary: map value array is not defaults-reachable, default should NOT be shown, got: %v", qtyField["default"])
	}
	// description 不受可达性影响，始终展示
	if qtyField["description"] != "数量" {
		t.Errorf("qty.description = %v, want 数量", qtyField["description"])
	}
}

// ======== 工具函数分支补测 ========

// TestParseJSONName 覆盖空标签、纯名称、带选项与 Go 1.27 encoding/json 保留字符规则的字段名提取
func TestParseJSONName(t *testing.T) {
	cases := []struct{ tag, want string }{
		{"", ""},
		{"name", "name"},
		{"name,omitempty", "name"},
		{",omitempty", ""},
		{"-,", "-"},
		{"a b", "a b"},
		{"a\tb", "a\tb"},
		{"1abc", "1abc"},
		{"名字", "名字"},
		{"a'b", "a"},
		{"a\"b", "a"},
		{"'q'", ""},
		{"\xff", "\uFFFD"},
	}
	for _, c := range cases {
		if got := parseJSONName(c.tag); got != c.want {
			t.Errorf("parseJSONName(%q) = %q, want %q", c.tag, got, c.want)
		}
	}
}

type oaTaggedEmbedInner struct {
	V string
}

type oaTaggedEmbedValidReq struct {
	oaTaggedEmbedInner `json:"inner"`
}

type oaTaggedEmbedInvalidReq struct {
	oaTaggedEmbedInner `json:"'q'"`
}

type oaTaggedEmbedOmittedReq struct {
	oaTaggedEmbedInner `json:"-"`
}

// TestTaggedEmbeddedStructs_InvalidJSONNameFlattened 验证带非法 json 名的匿名嵌入不按具名嵌套处理：
// 与 encoding/json 一致回退字段名后扁平展开；`json:"-"` 的匿名嵌入整体排除，只有合法 json 名的匿名嵌入才计入嵌套类型。
func TestTaggedEmbeddedStructs_InvalidJSONNameFlattened(t *testing.T) {
	if got := taggedEmbeddedStructs(reflect.TypeOf(oaTaggedEmbedValidReq{})); len(got) != 1 || got[0] != reflect.TypeOf(oaTaggedEmbedInner{}) {
		t.Fatalf("合法 json 名的匿名嵌入应计入嵌套类型，实际 %v", got)
	}
	if got := taggedEmbeddedStructs(reflect.TypeOf(oaTaggedEmbedInvalidReq{})); len(got) != 0 {
		t.Fatalf("非法 json 名的匿名嵌入不应计入嵌套类型，实际 %v", got)
	}
	if got := taggedEmbeddedStructs(reflect.TypeOf(oaTaggedEmbedOmittedReq{})); len(got) != 0 {
		t.Fatalf("json:\"-\" 的匿名嵌入不应计入嵌套类型，实际 %v", got)
	}
}

// TestJSONMemberName_DifferentialAgainstEncodingJSON 用 encoding/json 作为 oracle
// 比对标签成员名解析：每个标签经 reflect.StructOf 生成真实结构体并 Marshal，
// 既断言显式期望，也断言 jsonMemberName 与 encoding/json 实际输出的键一致。
func TestJSONMemberName_DifferentialAgainstEncodingJSON(t *testing.T) {
	cases := []struct{ name, tag, want string }{
		{"empty", "", "Field"},
		{"plain", "name", "name"},
		{"options", "name,omitempty", "name"},
		{"omit", "-", ""},
		{"dash name", "-,", "-"},
		{"leading comma", ",omitempty", "Field"},
		{"space allowed", "a b", "a b"},
		{"tab allowed", "a\tb", "a\tb"},
		{"digit prefix", "1abc", "1abc"},
		{"non-ascii", "名字", "名字"},
		{"single quote identifier", "a'b", "a"},
		{"double quote identifier", `a"b`, "a"},
		{"backslash reparse identifier", `a\b`, "a"},
		{"single quoted literal falls back", "'q'", "Field"},
		{"invalid utf8 replaced", "\xff", "\uFFFD"},
		{"comma options", "a,b", "a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rawTag := "json:" + strconv.Quote(tc.tag)
			st := reflect.StructOf([]reflect.StructField{{
				Name: "Field",
				Type: reflect.TypeOf(""),
				Tag:  reflect.StructTag(rawTag),
			}})
			v := reflect.New(st).Elem()
			v.Field(0).SetString("x")
			b, err := json.Marshal(v.Interface())
			if err != nil {
				t.Fatalf("json.Marshal(%s): %v", rawTag, err)
			}
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatalf("json.Unmarshal(%s): %v", b, err)
			}
			oracle := ""
			if len(m) > 0 {
				if len(m) != 1 {
					t.Fatalf("期望恰好一个 JSON 成员，实际 %v", m)
				}
				for k := range m {
					oracle = k
				}
			}
			if oracle != tc.want {
				t.Fatalf("encoding/json 解析标签 %q 的键 = %q，显式期望 %q", tc.tag, oracle, tc.want)
			}
			got := parseJSONName(tc.tag)
			if got == "" {
				got = "Field"
			}
			if tc.tag != "-" && got != oracle {
				t.Fatalf("jsonMemberName(%q) = %q，encoding/json 实际键 = %q", tc.tag, got, oracle)
			}
		})
	}
}

// FuzzJSONMemberNameMatchesEncodingJSON 以 encoding/json 为差分 oracle 模糊标签名解析：
// 标签按原样写回 reflect.StructOf 的真实结构体标签并 Marshal，比较实际键与 jsonMemberName；
// "json:\"-\"" 的排除语义由定向用例覆盖，这里不参与比较。输入上限 128 字节。
func FuzzJSONMemberNameMatchesEncodingJSON(f *testing.F) {
	for _, seed := range []string{
		"name", "name,omitempty", "-,", ",omitempty", "a b", "a\tb", "a'b", `a"b`, `a\b`,
		"1abc", "名字", "'q'", "a,b", " a", "a`b", "😀", "\xff",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, tag string) {
		if len(tag) > 128 || tag == "-" {
			t.Skip("标签长度超过上限或为排除标记")
		}
		rawTag := "json:" + strconv.Quote(tag)
		st := reflect.StructOf([]reflect.StructField{{
			Name: "Field",
			Type: reflect.TypeOf(""),
			Tag:  reflect.StructTag(rawTag),
		}})
		v := reflect.New(st).Elem()
		v.Field(0).SetString("x")
		b, err := json.Marshal(v.Interface())
		if err != nil {
			t.Skipf("encoding/json 拒绝畸形标签 %q：%v", tag, err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("json.Unmarshal 失败：%v", err)
		}
		if len(m) != 1 {
			t.Fatalf("标签 %q 期望恰好一个 JSON 成员，实际 %v", tag, m)
		}
		var oracle string
		for k := range m {
			oracle = k
		}
		got := parseJSONName(tag)
		if got == "" {
			got = "Field"
		}
		if got != oracle {
			t.Fatalf("标签 %q 解析名 %q 与 encoding/json 实际键 %q 不一致", tag, got, oracle)
		}
	})
}

// TestCoerceExample 覆盖各 schema 类型的转换成功与失败回退分支
func TestCoerceExample(t *testing.T) {
	cases := []struct {
		name string
		typ  string
		raw  string
		want any
	}{
		{"integer ok", "integer", "12", int64(12)},
		{"integer invalid", "integer", "abc", "abc"},
		{"number ok", "number", "1.5", 1.5},
		{"number invalid", "number", "xyz", "xyz"},
		{"boolean ok", "boolean", "true", true},
		{"boolean invalid", "boolean", "notbool", "notbool"},
		{"string passthrough", "string", "hello", "hello"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := coerceExample(map[string]any{"type": c.typ}, c.raw)
			if got != c.want {
				t.Fatalf("coerceExample(%q, %q) = %v (%T), want %v (%T)", c.typ, c.raw, got, got, c.want, c.want)
			}
		})
	}
}

// TestHasFileFieldVariants 覆盖非结构体、文件切片、未导出字段与嵌入字段的判定分支
func TestHasFileFieldVariants(t *testing.T) {
	type withFileSlice struct{ Files []*multipart.FileHeader }
	type withUnexportedFile struct{ file *multipart.FileHeader }
	type embedFileBase struct{ File *multipart.FileHeader }
	type withEmbeddedFile struct {
		embedFileBase
		Title string
	}
	cases := []struct {
		name string
		typ  reflect.Type
		want bool
	}{
		{"non struct", reflect.TypeOf(0), false},
		{"no file field", reflect.TypeOf(helloReq{}), false},
		{"file slice", reflect.TypeOf(withFileSlice{}), true},
		{"unexported file skipped", reflect.TypeOf(withUnexportedFile{}), false},
		{"embedded file field", reflect.TypeOf(withEmbeddedFile{}), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasFileField(buildStructMeta(tc.typ)); got != tc.want {
				t.Fatalf("hasFileField(%v) = %v, want %v", tc.typ, got, tc.want)
			}
		})
	}
}

// TestUniqueNameCollision 覆盖匿名结构体命名、重名追加序号、同注册键复用已有名、
// 同一类型的 JSON 与 form 两种 schema 分配不同名，以及响应角色固定使用 "Response" 后缀命名的分支
func TestUniqueNameCollision(t *testing.T) {
	g := &openAPIGenerator{nameToType: map[string]schemaKey{}}
	t1 := reflect.TypeOf(struct{ A int }{})
	t2 := reflect.TypeOf(struct{ B string }{})
	anon := schemaBaseName(t1, roleRequest, true)

	if n := g.uniqueName(schemaKey{t: t1}, anon); n != "AnonymousStruct" {
		t.Fatalf("first anonymous name = %q, want AnonymousStruct", n)
	}
	if n := g.uniqueName(schemaKey{t: t2}, anon); n != "AnonymousStruct2" {
		t.Fatalf("colliding anonymous name = %q, want AnonymousStruct2", n)
	}
	if n := g.uniqueName(schemaKey{t: t1}, anon); n != "AnonymousStruct" {
		t.Fatalf("same type should reuse existing name, got %q", n)
	}
	if n := g.uniqueName(schemaKey{t: t1, form: true}, anon); n != "AnonymousStruct3" {
		t.Fatalf("form schema of same type should get a distinct name, got %q", n)
	}
	// 响应角色带固定后缀：与同类型的请求 schema 名字天然不同，可直接从名字分辨用途
	resAnon := schemaBaseName(t1, roleResponse, false)
	if resAnon != "AnonymousStructResponse" {
		t.Fatalf("response base name = %q, want AnonymousStructResponse", resAnon)
	}
	if n := g.uniqueName(schemaKey{t: t1, role: roleResponse}, resAnon); n != "AnonymousStructResponse" {
		t.Fatalf("response schema name = %q, want AnonymousStructResponse", n)
	}
}

// newTestGenerator 构造字段初始化完整的测试用生成器，供直接调用内部方法补分支
func newTestGenerator() *openAPIGenerator {
	return &openAPIGenerator{
		schemas:           map[string]any{},
		typeNames:         map[schemaKey]string{},
		nameToType:        map[string]schemaKey{},
		reachedViaValue:   map[reflect.Type]bool{},
		reachedByDefaults: map[reflect.Type]bool{},
		wrapperData:       map[string]map[string]any{},
	}
}

// TestOpenAPIBuilderNonStructBranches 覆盖生成器各函数对非结构体 Req 的跳过分支
func TestOpenAPIBuilderNonStructBranches(t *testing.T) {
	g := newTestGenerator()
	if got := g.buildQueryParams(reflect.TypeOf(0), structMeta{}, nil); got != nil {
		t.Fatalf("buildQueryParams(non-struct) = %v, want nil", got)
	}
	if got := g.buildRequestBody(reflect.TypeOf(0), structMeta{}, false); got != nil {
		t.Fatalf("buildRequestBody(non-struct) = %v, want nil", got)
	}
	if got := g.registerRequestSchema(reflect.TypeOf(0), structMeta{}, false, true); got["type"] != "object" {
		t.Fatalf("registerRequestSchema(non-struct) = %v, want generic object", got)
	}
	if got := g.registerResponseSchema(reflect.TypeOf(0)); got["type"] != "object" {
		t.Fatalf("registerResponseSchema(non-struct) = %v, want generic object", got)
	}
}

// TestGenerateOpenAPI_InvalidResponseWrapperPanic 验证非结构体、占位字段数量错误或
// 参与输出的导出字段缺少显式 json 名时立即 panic，不再静默回退或生成歧义 schema。
func TestGenerateOpenAPI_InvalidResponseWrapperPanic(t *testing.T) {
	type noPlaceholder struct {
		Code int `json:"code"`
	}
	type multiplePlaceholders struct {
		Data  any `json:"data"`
		Extra any `json:"extra"`
	}
	type missingJSONName struct {
		Data any `json:"data"`
		Code int
	}
	cases := []struct {
		name    string
		wrapper any
		want    string
	}{
		{name: "non struct", wrapper: 42, want: "must be a struct"},
		{name: "no placeholder", wrapper: noPlaceholder{}, want: "exactly one"},
		{name: "multiple placeholders", wrapper: multiplePlaceholders{}, want: "exactly one"},
		{name: "missing json name", wrapper: missingJSONName{}, want: "must declare a non-empty json name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectPanicContains(t, []string{"ResponseWrapper", tc.want}, func() {
				GenerateOpenAPI(NewRouter(), OpenAPIInfo{ResponseWrapper: tc.wrapper})
			})
		})
	}
}

// TestWrapResponseSchemaNonStruct 覆盖 Res 非结构体时 AnonymousStruct 回退命名的分支
func TestWrapResponseSchemaNonStruct(t *testing.T) {
	g := newTestGenerator()
	ref := g.wrapResponseSchema(reflect.TypeOf(0))
	if ref["$ref"] != "#/components/schemas/Response_AnonymousStruct" {
		t.Fatalf("$ref = %v, want Response_AnonymousStruct", ref["$ref"])
	}
}

// TestBuildWrapperPropertiesSkipBranches 覆盖未导出字段与 json:"-" 字段的跳过分支
func TestBuildWrapperPropertiesSkipBranches(t *testing.T) {
	type wrapperWithSkip struct {
		unexported string
		Ignored    string `json:"-"`
		Payload    any    `json:"payload"`
	}
	g := newTestGenerator()
	g.responseWrapper = wrapperWithSkip{}
	wrapper := g.buildWrapperProperties(map[string]any{"type": "object"})
	props := wrapper["properties"].(map[string]any)
	if len(props) != 1 {
		t.Fatalf("props should only contain payload, got: %v", props)
	}
	if _, ok := props["payload"]; !ok {
		t.Fatalf("interface field should be mapped to data schema, got: %v", props)
	}
}

// TestBuildQueryParamsSkipBranches 覆盖绑定名为 "-" 与 ignore 标签字段的跳过分支
func TestBuildQueryParamsSkipBranches(t *testing.T) {
	g := newTestGenerator()
	meta := structMeta{fields: []fieldMeta{
		{name: "-", indices: []int{0}},
		{name: "ig", indices: []int{1}, field: reflect.StructField{
			Name: "Ig", Type: reflect.TypeOf(""), Tag: `ignore:"true"`,
		}},
	}}
	params := g.buildQueryParams(reflect.TypeOf(helloReq{}), meta, nil)
	if len(params) != 0 {
		t.Fatalf("ignored fields should produce no query params, got: %v", params)
	}
}

// TestGenerateOpenAPI_ResponseWrapperJSONDashComma 验证 ResponseWrapper 中 json:"-," 按
// encoding/json 语义命名为 "-"，而不是像 json:"-" 一样被排除；该 interface 字段可作为 data 占位符。
func TestGenerateOpenAPI_ResponseWrapperJSONDashComma(t *testing.T) {
	type dashWrapper struct {
		Payload any `json:"-,"`
		Code    int `json:"code"`
	}
	type dashReq struct{}
	type dashRes struct {
		OK bool `json:"ok"`
	}

	r := NewRouter()
	r.GET("/dash-wrapper", func(context.Context, dashReq) (dashRes, error) { return dashRes{}, nil })

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "dash", Version: "1", ResponseWrapper: dashWrapper{}})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	wrap, ok := schemas["Response_dashRes"].(map[string]any)
	if !ok {
		t.Fatalf("Response_dashRes schema missing: %v", schemas)
	}
	props := wrap["properties"].(map[string]any)
	payload, ok := props["-"].(map[string]any)
	if !ok {
		t.Fatalf(`json:"-," interface field should be emitted as property "-", got %v`, props)
	}
	if ref := payload["$ref"]; ref != "#/components/schemas/dashResResponse" {
		t.Errorf("property '-' $ref = %v, want dashResResponse", ref)
	}
	if typ := props["code"].(map[string]any)["type"]; typ != "integer" {
		t.Errorf("property code.type = %v, want integer", typ)
	}
}

// TestGenerateOpenAPI_ResponseWrapperJSONDashCommaSecondPlaceholder 验证 json:"-," 的 interface
// 字段参与占位符计数：它不能被当作排除而静默丢掉第二个 data 占位符。
func TestGenerateOpenAPI_ResponseWrapperJSONDashCommaSecondPlaceholder(t *testing.T) {
	type dashWrapper struct {
		Data any `json:"data"`
		Dash any `json:"-,"`
	}
	expectPanicContains(t, []string{"ResponseWrapper", "exactly one"}, func() {
		GenerateOpenAPI(NewRouter(), OpenAPIInfo{ResponseWrapper: dashWrapper{}})
	})
}

// TestGenerateOpenAPI_FileUploadSchemaNoNullable 锁死 openapi.md 的类型映射例外：
// 单文件与文件切片 schema 按 binary/array 描述，不附加 nullable（区别于普通切片/指针）。
func TestGenerateOpenAPI_FileUploadSchemaNoNullable(t *testing.T) {
	type oaFileSchemaReq struct {
		File  *multipart.FileHeader   `json:"file"`
		Files []*multipart.FileHeader `json:"files"`
	}
	type oaFileSchemaRes struct{}

	r := NewRouter()
	r.POST("/file-schema", func(context.Context, oaFileSchemaReq) (oaFileSchemaRes, error) {
		return oaFileSchemaRes{}, nil
	})
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "file", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	props := schemas["oaFileSchemaReq"].(map[string]any)["properties"].(map[string]any)

	file := props["file"].(map[string]any)
	if file["type"] != "string" || file["format"] != "binary" {
		t.Errorf("file schema = %v, want string/binary", file)
	}
	if _, has := file["nullable"]; has {
		t.Errorf("file schema must not carry nullable: %v", file)
	}

	files := props["files"].(map[string]any)
	if files["type"] != "array" {
		t.Errorf("files.type = %v, want array", files["type"])
	}
	if _, has := files["nullable"]; has {
		t.Errorf("file slice schema must not carry nullable: %v", files)
	}
	items := files["items"].(map[string]any)
	if items["type"] != "string" || items["format"] != "binary" {
		t.Errorf("files.items = %v, want string/binary", items)
	}
}

// ======== M1: 参数路由 OpenAPI 生成 ========

// TestGenerateOpenAPI_ParamRoute 验证参数路由被生成到 paths：路径模板保留 {name} 形式，
// 参数声明为 in:path 且 required:true；显式短路由与完整路由分别成为独立 operation；
// 路径参数不应同时作为 query 参数重复出现。
func TestGenerateOpenAPI_ParamRoute(t *testing.T) {
	type oaParamUserReq struct {
		ID int `json:"id"`
	}
	type oaParamUserRes struct {
		OK bool `json:"ok"`
	}
	commentHandler := func(_ context.Context, _ struct {
		PostID    int `json:"post_id"`
		CommentID int `json:"comment_id" default:"99"`
	}) (oaParamUserRes, error) {
		return oaParamUserRes{}, nil
	}

	r := NewRouter()
	r.GET("/users/{id}", func(_ context.Context, _ oaParamUserReq) (oaParamUserRes, error) {
		return oaParamUserRes{}, nil
	})
	r.GET("/posts/{post_id}/comments", commentHandler)
	r.GET("/posts/{post_id}/comments/{comment_id}", commentHandler)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Param", Version: "1.0.0"})
	paths := doc["paths"].(map[string]any)

	// 必选参数路由：路径模板保留 {id} 形式
	item, ok := paths["/users/{id}"].(map[string]any)
	if !ok {
		t.Fatalf("/users/{id} missing from paths, got keys: %v", paths)
	}
	get := item["get"].(map[string]any)
	params := get["parameters"].([]any)
	found := false
	for _, p := range params {
		pm := p.(map[string]any)
		if pm["name"] == "id" {
			found = true
			if pm["in"] != "path" {
				t.Errorf("id.in = %v, want path", pm["in"])
			}
			if pm["required"] != true {
				t.Errorf("id.required = %v, want true", pm["required"])
			}
		}
	}
	if !found {
		t.Fatalf("path parameter 'id' missing, got %v", params)
	}

	// 显式短路由：只有 post_id，独立 operation
	if _, ok := paths["/posts/{post_id}/comments"].(map[string]any); !ok {
		t.Fatalf("/posts/{post_id}/comments missing from paths, got keys: %v", paths)
	}

	// 显式完整路由：post_id/comment_id 均为必选 path 参数
	item2, ok := paths["/posts/{post_id}/comments/{comment_id}"].(map[string]any)
	if !ok {
		t.Fatalf("/posts/{post_id}/comments/{comment_id} missing from paths, got keys: %v", paths)
	}
	get2 := item2["get"].(map[string]any)
	requiredBy := map[string]bool{}
	inBy := map[string]any{}
	for _, p := range get2["parameters"].([]any) {
		pm := p.(map[string]any)
		name, _ := pm["name"].(string)
		inBy[name] = pm["in"]
		requiredBy[name], _ = pm["required"].(bool)
	}
	if requiredBy["post_id"] != true {
		t.Errorf("post_id.required = %v, want true", requiredBy["post_id"])
	}
	if requiredBy["comment_id"] != true {
		t.Errorf("comment_id.required = %v, want true (OpenAPI 3.0 requires all path params)", requiredBy["comment_id"])
	}
	// 路径参数不应同时出现在 query 中
	if inBy["post_id"] != "path" || inBy["comment_id"] != "path" {
		t.Errorf("path params should be declared in:path only, got %v", inBy)
	}
}

// ======== M3: 嵌入文件字段识别 ========

// TestGenerateOpenAPI_EmbeddedFileField 验证嵌入结构体中的文件字段也被识别为 multipart（M3）：
// requestBody content-type 为 multipart/form-data 而非 application/json
func TestGenerateOpenAPI_EmbeddedFileField(t *testing.T) {
	type oaEmbeddedFileBase struct {
		File *multipart.FileHeader `json:"file"`
	}
	type oaEmbedUploadReq struct {
		oaEmbeddedFileBase
		Title string `json:"title"`
	}

	r := NewRouter()
	r.POST("/embed-upload", func(_ context.Context, _ oaEmbedUploadReq) (oaFileUploadRes, error) {
		return oaFileUploadRes{}, nil
	})

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Embed", Version: "1.0.0"})
	paths := doc["paths"].(map[string]any)
	item := paths["/embed-upload"].(map[string]any)
	post := item["post"].(map[string]any)
	reqBody := post["requestBody"].(map[string]any)
	content := reqBody["content"].(map[string]any)
	if _, ok := content["multipart/form-data"]; !ok {
		t.Errorf("embedded file field: expected multipart/form-data, got keys: %v", content)
	}
	if _, ok := content["application/json"]; ok {
		t.Error("embedded file field: should NOT have application/json")
	}
}

// ======== n5: 输出确定性排序 ========

// TestGenerateOpenAPI_Deterministic 验证多次生成的输出字节级一致：
// 不同包同名类型的 schema 序号归属随 map 遍历顺序逐次变化（修复前），
// 修复后 method/path 排序保证输出确定性，快照测试/增量 diff 友好
func TestGenerateOpenAPI_Deterministic(t *testing.T) {
	type oaParamUserReq struct {
		ID int `json:"id"`
	}
	type oaParamUserRes struct {
		OK bool `json:"ok"`
	}

	mk := func() []byte {
		r := NewRouter()
		r.POST("/zebra", oaCreateUser)
		r.GET("/alpha", func(_ context.Context, _ oaListReq) (oaListRes, error) {
			return oaListRes{}, nil
		})
		r.GET("/users/{id}", func(_ context.Context, _ oaParamUserReq) (oaParamUserRes, error) {
			return oaParamUserRes{}, nil
		})
		doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Det", Version: "1.0.0"})
		b, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	}

	first := mk()
	for i := 0; i < 5; i++ {
		if got := mk(); !bytes.Equal(got, first) {
			t.Fatalf("iteration %d: output differs from first run", i)
		}
	}
}

// ======== n6: coerceExample array 分支 ========

// TestCoerceExampleArray 覆盖 schema type=array 的转换分支（n6）：
// 按逗号切分后逐元素按 items 类型递归转换；Trim 后为空视为空切片
func TestCoerceExampleArray(t *testing.T) {
	cases := []struct {
		name   string
		schema map[string]any
		raw    string
		want   any
	}{
		{"array of string", map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "a,b,c", []any{"a", "b", "c"}},
		{"array of integer", map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}, "1,2", []any{int64(1), int64(2)}},
		{"array of boolean", map[string]any{"type": "array", "items": map[string]any{"type": "boolean"}}, "true,false", []any{true, false}},
		{"empty string", map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "", []any{}},
		{"commas only", map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, ",,,", []any{}},
		{"element spaces trimmed", map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}, " 1 , 2 ", []any{int64(1), int64(2)}},
		{"invalid element falls back to raw string", map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}, "1,abc", []any{int64(1), "abc"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := coerceExample(c.schema, c.raw)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("coerceExample(%v, %q) = %#v (%T), want %#v (%T)", c.schema, c.raw, got, got, c.want, c.want)
			}
		})
	}
}

// TestGenerateOpenAPI_NilReqResEntry 覆盖 buildOperation 对 reqType/resType
// 为 nil 的 entry 返回空并被跳过的防御分支（注册路径不可达，直接构造路由记录）。
func TestGenerateOpenAPI_NilReqResEntry(t *testing.T) {
	r := NewRouter()
	r.routes = append(r.routes, routeRecord{
		method: http.MethodGet,
		path:   "/ghost",
		entry:  &routeEntry{handlerName: "ghost"},
	})
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	paths, _ := doc["paths"].(map[string]any)
	if _, ok := paths["/ghost"]; ok {
		t.Fatalf("reqType/resType 为 nil 的路由不应出现在文档中: %v", paths)
	}
}

type walkSub struct {
	Name string `json:"name" default:"n"`
}

type mapWalkReq struct {
	A map[string][]*walkSub `json:"a"`
	B map[string][]walkSub  `json:"b"`
	C map[string]*walkSub   `json:"c"`
}

type mapWalkRes struct{ Ok bool }

// TestGenerateOpenAPI_MapContainerWalks 覆盖 walkTypeUsage / walkDefaultsReachability
// 对 map 值类型为切片（指针/值元素）与指针的穿透分支。
func TestGenerateOpenAPI_MapContainerWalks(t *testing.T) {
	r := NewRouter()
	r.POST("/walk", func(_ context.Context, req mapWalkReq) (mapWalkRes, error) {
		return mapWalkRes{Ok: true}, nil
	})
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	if doc["paths"] == nil {
		t.Fatal("文档应包含 paths")
	}
	if _, ok := doc["components"].(map[string]any)["schemas"].(map[string]any)["walkSub"]; !ok {
		t.Fatalf("map 容器穿透后应注册元素结构体 schema: %v", doc["components"])
	}
}

type querySkipReq struct {
	Hidden string                `json:"hidden" ignore:"true"`
	File   *multipart.FileHeader `json:"file"`
	Plain  string                `json:"plain"`
	M      map[string]string     `json:"m"`
	Nested walkSub               `json:"nested"`
}

// TestGenerateOpenAPI_QueryParamSkips 覆盖 buildQueryParams 跳过
// ignore 字段与文件字段的分支。
func TestGenerateOpenAPI_QueryParamSkips(t *testing.T) {
	r := NewRouter()
	r.GET("/skip", func(_ context.Context, req querySkipReq) (querySkipReq, error) { return req, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	paths := doc["paths"].(map[string]any)
	op := paths["/skip"].(map[string]any)["get"].(map[string]any)
	params, _ := op["parameters"].([]any)
	names := map[string]bool{}
	for _, p := range params {
		pm := p.(map[string]any)
		if pm["in"] == "query" {
			names[pm["name"].(string)] = true
		}
	}
	if names["hidden"] || names["file"] || names["m"] || names["nested"] {
		t.Fatalf("ignore/文件/map/结构体字段不应作为 query 参数: %v", names)
	}
	if !names["plain"] {
		t.Fatalf("普通字段应作为 query 参数: %v", names)
	}
}

// TestBuildPathParams_NonStruct 覆盖 reqType 非结构体时返回 nil 的防御分支（包内直调）。
func TestBuildPathParams_NonStruct(t *testing.T) {
	g := &openAPIGenerator{
		schemas:           map[string]any{},
		typeNames:         map[schemaKey]string{},
		nameToType:        map[string]schemaKey{},
		reachedViaValue:   map[reflect.Type]bool{},
		reachedByDefaults: map[reflect.Type]bool{},
		wrapperData:       map[string]map[string]any{},
	}
	if got := g.buildPathParams(reflect.TypeOf(42), structMeta{}, map[string]bool{"a": true}, nil, nil); got != nil {
		t.Fatalf("非结构体应返回 nil，实际: %v", got)
	}
}

type pathExtraReq struct {
	ID    int    `json:"id"`
	Extra string `json:"extra"`
}

// TestGenerateOpenAPI_PathParamExtraFields 覆盖 buildPathParams 遍历字段时
// 跳过非路径参数字段的分支。
func TestGenerateOpenAPI_PathParamExtraFields(t *testing.T) {
	r := NewRouter()
	r.GET("/u/{id}", func(_ context.Context, req pathExtraReq) (pathExtraReq, error) { return req, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	paths := doc["paths"].(map[string]any)
	op := paths["/u/{id}"].(map[string]any)["get"].(map[string]any)
	params, _ := op["parameters"].([]any)
	pathParams := map[string]bool{}
	for _, p := range params {
		pm := p.(map[string]any)
		if pm["in"] == "path" {
			pathParams[pm["name"].(string)] = true
		}
	}
	if !pathParams["id"] || pathParams["extra"] {
		t.Fatalf("path 参数应仅含 id: %v", pathParams)
	}
}

type schemaSkipReq struct {
	Secret string `json:"-"`
	Ign    string `json:"ign" ignore:"true"`
	Kept   string `json:"kept"`
}

// TestGenerateOpenAPI_SchemaFieldSkips 覆盖 registerStructSchema 跳过
// name 为 "-" 与 ignore 字段的分支。
func TestGenerateOpenAPI_SchemaFieldSkips(t *testing.T) {
	r := NewRouter()
	r.POST("/schema", func(_ context.Context, req schemaSkipReq) (schemaSkipReq, error) { return req, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	schema := schemas["schemaSkipReq"].(map[string]any)
	props := schema["properties"].(map[string]any)
	if _, ok := props["Secret"]; ok {
		t.Fatal("json:\"-\" 字段不应出现在 schema")
	}
	if _, ok := props["ign"]; ok {
		t.Fatal("ignore 字段不应出现在 schema")
	}
	if _, ok := props["kept"]; !ok {
		t.Fatal("正常字段应出现在 schema")
	}
}

type mapKeyReq struct {
	M1 map[int]string `json:"m1" description:"int-keyed map"`
	M2 map[int]string `json:"m2"`
}

// TestGenerateOpenAPI_MapNonStringKey 覆盖 typeToSchema 对非 string key map
// 追加 key type 说明的两个分支（已有 description 追加 / 无 description 新建）。
func TestGenerateOpenAPI_MapNonStringKey(t *testing.T) {
	r := NewRouter()
	r.POST("/mapkey", func(_ context.Context, req mapKeyReq) (mapKeyReq, error) { return req, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	props := schemas["mapKeyReq"].(map[string]any)["properties"].(map[string]any)

	m1 := props["m1"].(map[string]any)
	d1, _ := m1["description"].(string)
	if !strings.Contains(d1, "int-keyed map") || !strings.Contains(d1, "key type: int") {
		t.Fatalf("已有 description 应追加 key type 说明: %q", d1)
	}
	m2 := props["m2"].(map[string]any)
	d2, _ := m2["description"].(string)
	if d2 != "key type: int" {
		t.Fatalf("无 description 应新建 key type 说明: %q", d2)
	}
}

type chanFieldReq struct {
	Ch chan int `json:"ch"`
}

// TestGenerateOpenAPI_UnmappableKindEmptySchema 覆盖 typeToSchema 对
// 无法映射的 Kind（chan）退化为空 schema 的 default 分支。
func TestGenerateOpenAPI_UnmappableKindEmptySchema(t *testing.T) {
	r := NewRouter()
	r.POST("/chan", func(_ context.Context, req chanFieldReq) (chanFieldReq, error) { return req, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	props := schemas["chanFieldReq"].(map[string]any)["properties"].(map[string]any)
	ch, ok := props["ch"].(map[string]any)
	if !ok || len(ch) != 0 {
		t.Fatalf("chan 字段应退化为空 schema，实际: %v", props["ch"])
	}
}

// ========== deprecated 标签测试（行为说明见 docs/openapi.md「deprecated 标记」） ==========

// assertDeprecatedTrue 断言 map 节点含 "deprecated": true（键访问 + 布尔比较）。
func assertDeprecatedTrue(t *testing.T, m map[string]any, what string) {
	t.Helper()
	v, ok := m["deprecated"]
	if !ok || v != true {
		t.Errorf("%s 应含 \"deprecated\": true，实际: %v", what, m)
	}
}

// assertNoDeprecated 断言 map 节点不存在 deprecated 键（真正不写入的场景）。
func assertNoDeprecated(t *testing.T, m map[string]any, what string) {
	t.Helper()
	if _, ok := m["deprecated"]; ok {
		t.Errorf("%s 不应含 deprecated 键，实际: %v", what, m)
	}
}

// findParam 在 parameters 列表中按 name 查找参数对象，找不到时终止测试。
func findParam(t *testing.T, params []any, name string) map[string]any {
	t.Helper()
	for _, p := range params {
		pm := p.(map[string]any)
		if pm["name"] == name {
			return pm
		}
	}
	t.Fatalf("parameters 中缺少 %q，实际: %v", name, params)
	return nil
}

type oaDepOpTrueReq struct {
	OpenAPIMeta `summary:"op true" deprecated:"true"`
	Name        string `json:"name"`
}

type oaDepOpFalseReq struct {
	OpenAPIMeta `summary:"op false" deprecated:"false"`
	Name        string `json:"name"`
}

type oaDepOpUnsetReq struct {
	OpenAPIMeta `summary:"op unset"`
	Name        string `json:"name"`
}

type oaDepOpNoMetaReq struct {
	Name string `json:"name"`
}

type oaDepOpRes struct {
	OK bool `json:"ok"`
}

// TestGenerateOpenAPI_DeprecatedOperation 覆盖 §8.1 操作级 deprecated：
// OpenAPIMeta 设置 deprecated:"true" 时 Operation Object 含 "deprecated": true；
// 设置为 "false"、未设置、以及 Req 未嵌入 OpenAPIMeta 时均不输出 deprecated 键。
func TestGenerateOpenAPI_DeprecatedOperation(t *testing.T) {
	r := NewRouter()
	r.POST("/dep/true", func(_ context.Context, _ oaDepOpTrueReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
	r.POST("/dep/false", func(_ context.Context, _ oaDepOpFalseReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
	r.POST("/dep/unset", func(_ context.Context, _ oaDepOpUnsetReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
	r.POST("/dep/nometa", func(_ context.Context, _ oaDepOpNoMetaReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1.0.0"})
	paths := doc["paths"].(map[string]any)

	cases := []struct {
		name string
		path string
		want bool
	}{
		{"true", "/dep/true", true},
		{"false", "/dep/false", false},
		{"unset", "/dep/unset", false},
		{"no OpenAPIMeta", "/dep/nometa", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			op := paths[tc.path].(map[string]any)["post"].(map[string]any)
			if tc.want {
				assertDeprecatedTrue(t, op, "Operation Object")
			} else {
				assertNoDeprecated(t, op, "Operation Object")
			}
		})
	}
}

type oaDepFieldBodyReq struct {
	Old   string `json:"old" deprecated:"true"`
	Off   string `json:"off" deprecated:"false"`
	Plain string `json:"plain"`
}

type oaDepFieldBodyRes struct {
	Legacy string `json:"legacy" deprecated:"true"`
	Off    string `json:"off" deprecated:"false"`
	Plain  string `json:"plain"`
}

type oaDepFieldQueryReq struct {
	ID    int    `json:"id" deprecated:"true"`
	Q     string `json:"q" deprecated:"true"`
	Off   string `json:"off" deprecated:"false"`
	Plain string `json:"plain"`
}

// oaDepResolveRef 精确校验引用目标并返回该引用指向的 schema。
func oaDepResolveRef(t *testing.T, schemas, ref map[string]any, wantName string) map[string]any {
	t.Helper()
	wantRef := "#/components/schemas/" + wantName
	if ref["$ref"] != wantRef {
		t.Fatalf("schema.$ref = %v, want %q", ref["$ref"], wantRef)
	}
	name := strings.TrimPrefix(ref["$ref"].(string), "#/components/schemas/")
	obj, ok := schemas[name].(map[string]any)
	if !ok {
		t.Fatalf("引用 %q 缺少目标 schema，实际: %v", wantRef, schemas[name])
	}
	return obj
}

// TestGenerateOpenAPI_DeprecatedField 验证请求、响应引用链及 query/path 参数的 true 标记与 false/未设置省略。
func TestGenerateOpenAPI_DeprecatedField(t *testing.T) {
	cases := []struct {
		location string
		field    string
		want     bool
	}{
		{"body", "old", true},
		{"body", "off", false},
		{"body", "plain", false},
		{"response", "legacy", true},
		{"response", "off", false},
		{"response", "plain", false},
		{"query", "q", true},
		{"query", "off", false},
		{"query", "plain", false},
		{"path", "id", true},
		{"path", "off", false},
		{"path", "plain", false},
	}
	for _, tc := range cases {
		t.Run(tc.location+"/"+tc.field, func(t *testing.T) {
			r := NewRouter()
			path, method := "/dep/field", "post"
			if tc.location == "query" || tc.location == "path" {
				method = "get"
				if tc.location == "path" {
					path += "/{" + tc.field + "}"
				}
				r.GET(path, func(_ context.Context, _ oaDepFieldQueryReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
			} else {
				r.POST(path, func(_ context.Context, _ oaDepFieldBodyReq) (oaDepFieldBodyRes, error) {
					return oaDepFieldBodyRes{}, nil
				})
			}
			doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1.0.0"})
			op := doc["paths"].(map[string]any)[path].(map[string]any)[method].(map[string]any)
			schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
			var nodes []map[string]any
			switch tc.location {
			case "body":
				ref := op["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
				obj := oaDepResolveRef(t, schemas, ref, "oaDepFieldBodyReq")
				nodes = append(nodes, obj["properties"].(map[string]any)[tc.field].(map[string]any))
			case "response":
				ref := op["responses"].(map[string]any)["200"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
				wrapper := oaDepResolveRef(t, schemas, ref, "Response_oaDepFieldBodyRes")
				dataRef := wrapper["properties"].(map[string]any)["data"].(map[string]any)
				res := oaDepResolveRef(t, schemas, dataRef, "oaDepFieldBodyResResponse")
				nodes = append(nodes, res["properties"].(map[string]any)[tc.field].(map[string]any))
			default:
				pm := findParam(t, op["parameters"].([]any), tc.field)
				if pm["in"] != tc.location {
					t.Fatalf("%s.in = %v, want %s", tc.field, pm["in"], tc.location)
				}
				nodes = append(nodes, pm, pm["schema"].(map[string]any))
			}
			for i, node := range nodes {
				what := fmt.Sprintf("%s.%s 节点 %d", tc.location, tc.field, i)
				if tc.want {
					assertDeprecatedTrue(t, node, what)
				} else {
					assertNoDeprecated(t, node, what)
				}
			}
		})
	}
}

type oaDepInteractReq struct {
	Hidden  string `json:"hidden" ignore:"true" deprecated:"true"`
	Must    string `json:"must" nonzero:"true" deprecated:"true"`
	WithDef string `json:"withDef" default:"legacy" deprecated:"true"`
}

// TestGenerateOpenAPI_DeprecatedTagInteraction 验证 ignore 优先隐藏字段、nonzero/default 与 deprecated 并存。
func TestGenerateOpenAPI_DeprecatedTagInteraction(t *testing.T) {
	cases := []struct {
		name        string
		field       string
		hidden      bool
		required    bool
		wantDefault any
	}{
		{"ignore", "hidden", true, false, nil},
		{"nonzero", "must", false, true, nil},
		{"default", "withDef", false, false, "legacy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRouter()
			r.POST("/dep/interact", func(_ context.Context, _ oaDepInteractReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
			doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1.0.0"})
			schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
			obj := schemas["oaDepInteractReq"].(map[string]any)
			props := obj["properties"].(map[string]any)
			required, _ := obj["required"].([]any)
			found := false
			for _, name := range required {
				if name == tc.field {
					found = true
				}
			}
			if found != tc.required {
				t.Errorf("%s required = %v, want %v; required: %v", tc.field, found, tc.required, required)
			}
			if tc.hidden {
				if _, ok := props[tc.field]; ok {
					t.Errorf("ignore:true 字段 %s 不应出现在 properties，实际: %v", tc.field, props[tc.field])
				}
				return
			}
			p := props[tc.field].(map[string]any)
			assertDeprecatedTrue(t, p, "属性 "+tc.field)
			if tc.wantDefault == nil {
				if _, ok := p["default"]; ok {
					t.Errorf("%s 不应含 default，实际: %v", tc.field, p)
				}
			} else if p["default"] != tc.wantDefault {
				t.Errorf("%s.default = %v, want %v", tc.field, p["default"], tc.wantDefault)
			}
		})
	}
}

// TestOpenAPIDeprecated_ValueStructField_AllOfWrapEffective 锁死 DOC-25：值嵌套 struct 的
// deprecated 必须由 allOf 外层承载。写成 $ref 兄弟键不是"工具忽略"那么轻——kin-openapi 会以
// "extra sibling fields" 拒绝整份文档，Swagger/代码生成/网关接入会直接失败。
func TestOpenAPIDeprecated_ValueStructField_AllOfWrapEffective(t *testing.T) {
	type oaDepValSub struct {
		V string `json:"v"`
	}
	type oaDepValReq struct {
		Sub oaDepValSub `json:"sub" deprecated:"true"`
	}
	r := NewRouter()
	r.POST("/dep/valsub", func(_ context.Context, _ oaDepValReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1.0.0"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	sub := schemas["oaDepValReq"].(map[string]any)["properties"].(map[string]any)["sub"].(map[string]any)
	assertSchemaRef(t, sub, "#/components/schemas/oaDepValSub", "值类型嵌套 struct 字段 sub")
	if _, isRef := sub["$ref"]; isRef {
		t.Fatalf("带装饰的值嵌套 struct 顶层不应出现 $ref，实际: %v", sub)
	}
	if _, hasNullable := sub["nullable"]; hasNullable {
		t.Fatalf("值嵌套 struct 不应 nullable，实际: %v", sub)
	}
	assertDeprecatedTrue(t, sub, "值类型嵌套 struct 字段 sub（allOf 包装顶层）")
	loadGeneratedOpenAPI(t, doc)
}

// TestOpenAPIDeprecated_PtrStructField_AllOfWrapEffective 验证 *Struct 的 nullable/allOf 包装在外层承载 deprecated，而非顶层 $ref 兄弟键。
func TestOpenAPIDeprecated_PtrStructField_AllOfWrapEffective(t *testing.T) {
	type oaDepPtrSub struct {
		V string `json:"v"`
	}
	type oaDepPtrReq struct {
		Sub *oaDepPtrSub `json:"sub" deprecated:"true"`
	}
	r := NewRouter()
	r.POST("/dep/ptrsub", func(_ context.Context, _ oaDepPtrReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1.0.0"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	sub := schemas["oaDepPtrReq"].(map[string]any)["properties"].(map[string]any)["sub"].(map[string]any)
	if sub["nullable"] != true {
		t.Errorf("sub.nullable = %v, want true", sub["nullable"])
	}
	allOf, ok := sub["allOf"].([]any)
	if !ok || len(allOf) != 1 {
		t.Fatalf("sub.allOf 应为单元素列表，实际: %v", sub["allOf"])
	}
	if allOf[0].(map[string]any)["$ref"] != "#/components/schemas/oaDepPtrSub" {
		t.Errorf("sub.allOf[0] 应引用 oaDepPtrSub，实际: %v", allOf[0])
	}
	if _, isRef := sub["$ref"]; isRef {
		t.Errorf("指针嵌套 struct 字段顶层不应出现 $ref，实际: %v", sub)
	}
	assertDeprecatedTrue(t, sub, "指针嵌套 struct 字段 sub（allOf 包装顶层）")
	// allOf[0] 必须是裸 $ref：装饰只保留在最外层一处，内层副本由 stripFieldDecorations 摘除
	// （DOC-25：内层副本曾是非法的 $ref 兄弟键，会让整份文档校验失败）。
	inner := allOf[0].(map[string]any)
	if len(inner) != 1 {
		t.Fatalf("allOf[0] 应是裸 $ref，实际: %v", inner)
	}
	loadGeneratedOpenAPI(t, doc)
}

// TestOpenAPIDeprecated_ContainerField_NodeCarriesElementDoesNot 验证容器字段保留 deprecated，而使用 emptyField 的 items/map value 不继承该标记。
func TestOpenAPIDeprecated_ContainerField_NodeCarriesElementDoesNot(t *testing.T) {
	type oaDepContainerReq struct {
		Tags []string       `json:"tags" deprecated:"true"`
		M    map[string]int `json:"m" deprecated:"true"`
	}
	r := NewRouter()
	r.POST("/dep/container", func(_ context.Context, _ oaDepContainerReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1.0.0"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	props := schemas["oaDepContainerReq"].(map[string]any)["properties"].(map[string]any)

	tags := props["tags"].(map[string]any)
	if tags["type"] != "array" {
		t.Fatalf("tags.type = %v, want array", tags["type"])
	}
	assertDeprecatedTrue(t, tags, "切片容器顶层节点 tags")
	assertNoDeprecated(t, tags["items"].(map[string]any), "tags.items 元素")

	m := props["m"].(map[string]any)
	if m["type"] != "object" {
		t.Fatalf("m.type = %v, want object", m["type"])
	}
	assertDeprecatedTrue(t, m, "map 容器顶层节点 m")
	assertNoDeprecated(t, m["additionalProperties"].(map[string]any), "m.additionalProperties 元素")
}

// TestOpenAPIDeprecated_MultiLayerContainer_DeprecatedShownDefaultSuppressed 验证仅经多层容器到达时 int/*int default 均抑制而 deprecated 保留且不传播到元素。
func TestOpenAPIDeprecated_MultiLayerContainer_DeprecatedShownDefaultSuppressed(t *testing.T) {
	type oaDepMultiInner struct {
		Old    string `json:"old" deprecated:"true"`
		Cnt    int    `json:"cnt" default:"1"`
		PtrCnt *int   `json:"ptrCnt" default:"1"`
	}
	type oaDepMultiReq struct {
		Deep map[string][]oaDepMultiInner `json:"deep" deprecated:"true"`
	}
	r := NewRouter()
	r.POST("/dep/multi", func(_ context.Context, _ oaDepMultiReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1.0.0"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	deep := schemas["oaDepMultiReq"].(map[string]any)["properties"].(map[string]any)["deep"].(map[string]any)
	assertDeprecatedTrue(t, deep, "多层容器字段 deep")
	values := deep["additionalProperties"].(map[string]any)
	assertNoDeprecated(t, values, "deep.additionalProperties")
	items := values["items"].(map[string]any)
	assertNoDeprecated(t, items, "deep.additionalProperties.items")
	inner := oaDepResolveRef(t, schemas, items, "oaDepMultiInner")
	props := inner["properties"].(map[string]any)
	assertDeprecatedTrue(t, props["old"].(map[string]any), "多层容器内 Inner.old")
	for _, name := range []string{"cnt", "ptrCnt"} {
		field := props[name].(map[string]any)
		if _, has := field["default"]; has {
			t.Errorf("多层容器内 Inner.%s 的 default 应被抑制，实际: %v", name, field["default"])
		}
	}
}

// TestOpenAPIDeprecated_SelfReferentialType_DepthGuardKeepsOuter 验证自引用切片深度截断保留外层 deprecated 且不传播到元素。
func TestOpenAPIDeprecated_SelfReferentialType_DepthGuardKeepsOuter(t *testing.T) {
	type oaDepSelfRef []oaDepSelfRef
	type oaDepSelfRefReq struct {
		Field oaDepSelfRef `json:"field" deprecated:"true"`
	}
	r := NewRouter()
	r.POST("/dep/selfref", func(_ context.Context, _ oaDepSelfRefReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1.0.0"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	field := schemas["oaDepSelfRefReq"].(map[string]any)["properties"].(map[string]any)["field"].(map[string]any)
	if field["type"] != "array" {
		t.Fatalf("field.type = %v, want array", field["type"])
	}
	assertDeprecatedTrue(t, field, "自引用类型字段最外层 array 节点")

	// 沿 items 下钻直至被深度守卫截断为空 {}，中间节点均不应携带 deprecated。
	// typeToSchema 在 depth > maxPtrDerefDepth 时返回空 schema：字段自身 depth=0，
	// 前 maxPtrDerefDepth 层 items 仍为 array，第 maxPtrDerefDepth+1 层为空 {}。
	cur := field
	depth := 0
	for {
		items, ok := cur["items"].(map[string]any)
		if !ok {
			t.Fatalf("第 %d 层缺少 items，实际: %v", depth, cur)
		}
		depth++
		if len(items) == 0 {
			break
		}
		assertNoDeprecated(t, items, fmt.Sprintf("第 %d 层 items 元素", depth))
		cur = items
		if depth > maxPtrDerefDepth+2 {
			t.Fatalf("递归超过 maxPtrDerefDepth 仍未截断为空 schema")
		}
	}
	if depth != maxPtrDerefDepth+1 {
		t.Errorf("空 schema 出现层级 = %d, want %d（maxPtrDerefDepth+1）", depth, maxPtrDerefDepth+1)
	}
}

// oaDepReflectHandler 为动态请求类型构造不引用内部类型的独立响应 handler。
func oaDepReflectHandler(t *testing.T, reqType reflect.Type) any {
	t.Helper()
	resType := reflect.TypeFor[oaDepOpRes]()
	errType := reflect.TypeFor[error]()
	fnType := reflect.FuncOf([]reflect.Type{reflect.TypeFor[context.Context](), reqType}, []reflect.Type{resType, errType}, false)
	return reflect.MakeFunc(fnType, func(_ []reflect.Value) []reflect.Value {
		return []reflect.Value{reflect.Zero(resType), reflect.Zero(errType)}
	}).Interface()
}

// TestOpenAPIIgnoredPathParamsDeclared 验证 ignore:"true" 不抑制 path 参数声明：
// OpenAPI 要求路径模板的每个占位符都有对应 in: path 参数，故被 ignore 的路径字段仍声明为
// path 参数（并沿用 deprecated 标记），同时仍从 body schema 排除，GET 下也不重复声明为 query。
func TestOpenAPIIgnoredPathParamsDeclared(t *testing.T) {
	type oaDepIgnoredPathReq struct {
		Hidden string `json:"hidden" ignore:"true" deprecated:"true"`
		ID     string `json:"id" deprecated:"true"`
		Q      string `json:"q"`
	}
	type wantParam struct{ name, in string }
	cases := []struct {
		method   string
		register func(*Router, string, any, ...MiddlewareHandler)
	}{
		{http.MethodGet, (*Router).GET},
		{http.MethodPost, (*Router).POST},
	}
	for _, tc := range cases {
		for _, visiblePath := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/visible_path_%t", tc.method, visiblePath), func(t *testing.T) {
				r := NewRouter()
				path := "/dep/ignored/{hidden}"
				if visiblePath {
					path += "/{id}"
				}
				tc.register(r, path, func(_ context.Context, _ oaDepIgnoredPathReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
				doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1"})
				paths := doc["paths"].(map[string]any)
				item, ok := paths[path].(map[string]any)
				if !ok || len(paths) != 1 {
					t.Fatalf("路径模板 %q 必须保留，实际: %v", path, paths)
				}
				op := item[strings.ToLower(tc.method)].(map[string]any)
				params, _ := op["parameters"].([]any)

				// 模板占位符必须全部有声明：hidden 恒为 path（ignore 不抑制），
				// id 仅在模板含 {id} 时才是 path，否则作为 GET 的 query。
				want := []wantParam{{"hidden", "path"}}
				if visiblePath {
					want = append(want, wantParam{"id", "path"})
				}
				if tc.method == http.MethodGet {
					if !visiblePath {
						want = append(want, wantParam{"id", "query"})
					}
					want = append(want, wantParam{"q", "query"})
				}
				if len(params) != len(want) {
					t.Fatalf("parameters 数量 = %d, want %d; 实际: %v", len(params), len(want), params)
				}
				for i, w := range want {
					pm := params[i].(map[string]any)
					if pm["name"] != w.name || pm["in"] != w.in {
						t.Errorf("parameters[%d] = (%v, %v), want (%s, %s)", i, pm["name"], pm["in"], w.name, w.in)
					}
				}
				hidden := findParam(t, params, "hidden")
				if hidden["required"] != true {
					t.Errorf("hidden 是必填 path 参数，required = %v, want true", hidden["required"])
				}
				assertDeprecatedTrue(t, hidden, "被 ignore 的 path 参数 hidden")

				if tc.method == http.MethodPost {
					// ignore 仍作用于 body schema：hidden 被排除，但 path 声明保留。
					schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
					ref := op["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
					props := oaDepResolveRef(t, schemas, ref, "oaDepIgnoredPathReq")["properties"].(map[string]any)
					if _, exists := props["hidden"]; exists || len(props) != 2 {
						t.Errorf("body schema 仍应排除 hidden 且仅保留 id/q，实际: %v", props)
					}
				}
			})
		}
	}
}

// TestOpenAPIDeprecated_AllMethodsPathParams 验证九种方法先输出 path，GET/DELETE/HEAD 保留 query，其余保留完整 body。
func TestOpenAPIDeprecated_AllMethodsPathParams(t *testing.T) {
	type oaDepMethodsReq struct {
		Q  string `json:"q" nonzero:"true" description:"search text" example:"legacy" deprecated:"true"`
		ID string `json:"id" description:"resource id" example:"42" deprecated:"true"`
	}
	cases := []struct {
		method   string
		register func(*Router, string, any, ...MiddlewareHandler)
		query    bool
	}{
		{http.MethodGet, (*Router).GET, true},
		{http.MethodDelete, (*Router).DELETE, true},
		{http.MethodHead, (*Router).HEAD, true},
		{http.MethodPost, (*Router).POST, false},
		{http.MethodPut, (*Router).PUT, false},
		{http.MethodPatch, (*Router).PATCH, false},
		{http.MethodOptions, (*Router).OPTIONS, false},
		{http.MethodConnect, (*Router).CONNECT, false},
		{http.MethodTrace, (*Router).TRACE, false},
	}
	for _, tc := range cases {
		t.Run(tc.method, func(t *testing.T) {
			r := NewRouter()
			path := "/dep/methods/{id}"
			tc.register(r, path, func(_ context.Context, _ oaDepMethodsReq) (oaDepOpRes, error) { return oaDepOpRes{}, nil })
			doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1"})
			op := doc["paths"].(map[string]any)[path].(map[string]any)[strings.ToLower(tc.method)].(map[string]any)
			params, _ := op["parameters"].([]any)
			idSchema := map[string]any{"type": "string", "description": "resource id", "example": "42", "deprecated": true}
			qSchema := map[string]any{"type": "string", "description": "search text", "example": "legacy", "deprecated": true}
			wantParams := []any{map[string]any{"name": "id", "in": "path", "required": true, "schema": idSchema, "deprecated": true}}
			if tc.query {
				wantParams = append(wantParams, map[string]any{"name": "q", "in": "query", "required": true, "schema": qSchema, "deprecated": true})
			}
			if !reflect.DeepEqual(params, wantParams) {
				t.Errorf("parameters 应先 path 后 query 且无重复:\ngot  %#v\nwant %#v", params, wantParams)
			}
			if tc.query {
				if _, exists := op["requestBody"]; exists {
					t.Errorf("%s 不应生成 requestBody，实际: %v", tc.method, op["requestBody"])
				}
				return
			}
			wantBody := map[string]any{"required": true, "content": map[string]any{
				"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/oaDepMethodsReq"}},
			}}
			if !reflect.DeepEqual(op["requestBody"], wantBody) {
				t.Fatalf("%s requestBody = %#v, want %#v", tc.method, op["requestBody"], wantBody)
			}
			schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
			wantSchema := map[string]any{"type": "object", "properties": map[string]any{"id": idSchema, "q": qSchema}, "required": []any{"q"}}
			if !reflect.DeepEqual(schemas["oaDepMethodsReq"], wantSchema) {
				t.Errorf("新增 path 参数不得删改 body 字段:\ngot  %#v\nwant %#v", schemas["oaDepMethodsReq"], wantSchema)
			}
		})
	}
}

// TestOpenAPIDeprecated_MultipartDecoration 验证文件及文件切片保留描述/示例，true 标记仅在字段上且 false/未设置省略。
func TestOpenAPIDeprecated_MultipartDecoration(t *testing.T) {
	cases := []struct {
		name string
		tag  string
		want bool
	}{
		{"true", ` deprecated:"true"`, true},
		{"false", ` deprecated:"false"`, false},
		{"unset", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reqType := reflect.StructOf([]reflect.StructField{
				{Name: "File", Type: reflect.TypeFor[*multipart.FileHeader](), Tag: reflect.StructTag(`json:"file" description:"legacy upload" example:"legacy.txt"` + tc.tag)},
				{Name: "Files", Type: reflect.TypeFor[[]*multipart.FileHeader](), Tag: reflect.StructTag(`json:"files" description:"legacy uploads" example:"legacy.txt"` + tc.tag)},
			})
			r := NewRouter()
			r.POST("/dep/files", oaDepReflectHandler(t, reqType))
			doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1"})
			op := doc["paths"].(map[string]any)["/dep/files"].(map[string]any)["post"].(map[string]any)
			content := op["requestBody"].(map[string]any)["content"].(map[string]any)
			if len(content) != 1 {
				t.Fatalf("文件请求仅应使用 multipart/form-data，实际: %v", content)
			}
			ref := content["multipart/form-data"].(map[string]any)["schema"].(map[string]any)
			schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
			props := oaDepResolveRef(t, schemas, ref, "AnonymousStruct")["properties"].(map[string]any)
			for _, name := range []string{"file", "files"} {
				field := props[name].(map[string]any)
				if tc.want {
					assertDeprecatedTrue(t, field, name)
				} else {
					assertNoDeprecated(t, field, name)
				}
				want := map[string]any{"type": "string", "format": "binary", "description": "legacy upload", "example": "legacy.txt"}
				if name == "files" {
					want = map[string]any{"type": "array", "description": "legacy uploads", "example": []any{"legacy.txt"},
						"items": map[string]any{"type": "string", "format": "binary"}}
					assertNoDeprecated(t, field["items"].(map[string]any), "files.items")
				}
				if tc.want {
					want["deprecated"] = true
				}
				if !reflect.DeepEqual(field, want) {
					t.Errorf("%s schema = %#v, want %#v", name, field, want)
				}
			}
		})
	}
}

// oaDepAssertContainerDefaults 独立生成文档，沿容器引用校验 default 可达性与 deprecated 不向元素传播。
func oaDepAssertContainerDefaults(t *testing.T, inner reflect.Type, fields []reflect.StructField, wantPtrDefault bool) {
	t.Helper()
	reqType := reflect.StructOf(fields)
	r := NewRouter()
	r.POST("/dep/defaults", oaDepReflectHandler(t, reqType))
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1"})
	op := doc["paths"].(map[string]any)["/dep/defaults"].(map[string]any)["post"].(map[string]any)
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	ref := op["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	props := oaDepResolveRef(t, schemas, ref, "AnonymousStruct")["properties"].(map[string]any)
	for _, f := range fields {
		name := f.Tag.Get("json")
		node := props[name].(map[string]any)
		assertDeprecatedTrue(t, node, name+" 容器字段")
		ft := f.Type
		if ft.Kind() == reflect.Ptr {
			if node["nullable"] != true {
				t.Errorf("%s.nullable = %v, want true", name, node["nullable"])
			}
			ft = ft.Elem()
		}
		for ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array || ft.Kind() == reflect.Map {
			key, wantType := "items", "array"
			if ft.Kind() == reflect.Map {
				key, wantType = "additionalProperties", "object"
			}
			if node["type"] != wantType {
				t.Fatalf("%s.type = %v, want %s", name, node["type"], wantType)
			}
			name += "." + key
			node = node[key].(map[string]any)
			assertNoDeprecated(t, node, name+" 元素")
			ft = ft.Elem()
		}
		obj := oaDepResolveRef(t, schemas, node, inner.Name())
		innerProps := obj["properties"].(map[string]any)
		assertDeprecatedTrue(t, innerProps["old"].(map[string]any), inner.Name()+".old")
		for _, fieldName := range []string{"cnt", "ptrCnt"} {
			field := innerProps[fieldName].(map[string]any)
			if field["type"] != "integer" || field["format"] != "int64" {
				t.Errorf("%s.%s 应为 integer/int64，实际: %v", inner.Name(), fieldName, field)
			}
			if fieldName == "ptrCnt" && field["nullable"] != true {
				t.Errorf("%s.ptrCnt 应保留 nullable:true，实际: %v", inner.Name(), field)
			}
			if fieldName == "ptrCnt" && wantPtrDefault {
				if field["default"] != int64(1) {
					t.Errorf("%s.ptrCnt.default = %v, want int64(1)", inner.Name(), field["default"])
				}
			} else if _, exists := field["default"]; exists {
				t.Errorf("%s.%s 不应展示 default，实际: %v", inner.Name(), fieldName, field)
			}
		}
	}
}

// TestOpenAPIDeprecated_PointerContainerDefaults 验证字段外包单层指针的 slice/array/map 内 *int default 展示而 int default 不展示。
func TestOpenAPIDeprecated_PointerContainerDefaults(t *testing.T) {
	type oaDepPtrSliceInner struct {
		Old    string `json:"old" deprecated:"true"`
		Cnt    int    `json:"cnt" default:"1"`
		PtrCnt *int   `json:"ptrCnt" default:"1"`
	}
	type oaDepPtrArrayInner struct {
		Old    string `json:"old" deprecated:"true"`
		Cnt    int    `json:"cnt" default:"1"`
		PtrCnt *int   `json:"ptrCnt" default:"1"`
	}
	type oaDepPtrMapInner struct {
		Old    string `json:"old" deprecated:"true"`
		Cnt    int    `json:"cnt" default:"1"`
		PtrCnt *int   `json:"ptrCnt" default:"1"`
	}
	cases := []struct {
		name      string
		inner     reflect.Type
		container reflect.Type
	}{
		{"pointer_slice", reflect.TypeFor[oaDepPtrSliceInner](), reflect.TypeFor[*[]oaDepPtrSliceInner]()},
		{"pointer_array", reflect.TypeFor[oaDepPtrArrayInner](), reflect.TypeFor[*[2]oaDepPtrArrayInner]()},
		{"pointer_map", reflect.TypeFor[oaDepPtrMapInner](), reflect.TypeFor[*map[string]oaDepPtrMapInner]()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oaDepAssertContainerDefaults(t, tc.inner, []reflect.StructField{
				{Name: "Items", Type: tc.container, Tag: `json:"items" deprecated:"true"`},
			}, true)
		})
	}
}

// TestOpenAPIDeprecated_ContainerDefaultsReachability 对照单层/多层及同类型两者并存，仅可达的 *int 展示 default 且 deprecated 始终保留。
func TestOpenAPIDeprecated_ContainerDefaultsReachability(t *testing.T) {
	type oaDepSingleSliceInner struct {
		Old    string `json:"old" deprecated:"true"`
		Cnt    int    `json:"cnt" default:"1"`
		PtrCnt *int   `json:"ptrCnt" default:"1"`
	}
	type oaDepSingleArrayInner struct {
		Old    string `json:"old" deprecated:"true"`
		Cnt    int    `json:"cnt" default:"1"`
		PtrCnt *int   `json:"ptrCnt" default:"1"`
	}
	type oaDepSingleMapInner struct {
		Old    string `json:"old" deprecated:"true"`
		Cnt    int    `json:"cnt" default:"1"`
		PtrCnt *int   `json:"ptrCnt" default:"1"`
	}
	type oaDepOnlyDeepInner struct {
		Old    string `json:"old" deprecated:"true"`
		Cnt    int    `json:"cnt" default:"1"`
		PtrCnt *int   `json:"ptrCnt" default:"1"`
	}
	type oaDepMixedDepthInner struct {
		Old    string `json:"old" deprecated:"true"`
		Cnt    int    `json:"cnt" default:"1"`
		PtrCnt *int   `json:"ptrCnt" default:"1"`
	}
	cases := []struct {
		name           string
		inner          reflect.Type
		container      reflect.Type
		mixed          bool
		wantPtrDefault bool
	}{
		{"single_slice", reflect.TypeFor[oaDepSingleSliceInner](), reflect.TypeFor[[]oaDepSingleSliceInner](), false, true},
		{"single_array", reflect.TypeFor[oaDepSingleArrayInner](), reflect.TypeFor[[2]oaDepSingleArrayInner](), false, true},
		{"single_map", reflect.TypeFor[oaDepSingleMapInner](), reflect.TypeFor[map[string]oaDepSingleMapInner](), false, true},
		{"multi_only", reflect.TypeFor[oaDepOnlyDeepInner](), reflect.TypeFor[map[string][]oaDepOnlyDeepInner](), false, false},
		{"multi_and_single", reflect.TypeFor[oaDepMixedDepthInner](), reflect.TypeFor[map[string][]oaDepMixedDepthInner](), true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields := []reflect.StructField{{Name: "Items", Type: tc.container, Tag: `json:"items" deprecated:"true"`}}
			if tc.mixed {
				// 先注册多层字段再注册单层字段，防止 schema 首次注册顺序掩盖可达性并集。
				fields = append(fields, reflect.StructField{Name: "Flat", Type: reflect.SliceOf(tc.inner), Tag: `json:"flat" deprecated:"true"`})
			}
			oaDepAssertContainerDefaults(t, tc.inner, fields, tc.wantPtrDefault)
		})
	}
}

// TestOpenAPIDeprecated_ParseBoolInputs 验证 ParseBool 全部合法拼写及空/非法/空白输入在 operation、字段、query/path 上一致。
func TestOpenAPIDeprecated_ParseBoolInputs(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  bool
	}{
		{"true", "true", true},
		{"one", "1", true},
		{"lower_t", "t", true},
		{"upper_T", "T", true},
		{"upper_TRUE", "TRUE", true},
		{"title_True", "True", true},
		{"false", "false", false},
		{"zero", "0", false},
		{"lower_f", "f", false},
		{"upper_F", "F", false},
		{"upper_FALSE", "FALSE", false},
		{"title_False", "False", false},
		{"empty", "", false},
		{"invalid_word", "yes", false},
		{"invalid_number", "2", false},
		{"invalid_case", "tRuE", false},
		{"space", " ", false},
		{"tab_newline", "\t\n", false},
		{"leading_space", " true", false},
		{"trailing_space", "true ", false},
		{"padded_false", " false ", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tag := fmt.Sprintf("deprecated:%q", tc.input)
			reqType := reflect.StructOf([]reflect.StructField{
				{Name: "OpenAPIMeta", Type: reflect.TypeFor[OpenAPIMeta](), Anonymous: true, Tag: reflect.StructTag(tag)},
				{Name: "ID", Type: reflect.TypeFor[string](), Tag: reflect.StructTag(`json:"id" ` + tag)},
				{Name: "Q", Type: reflect.TypeFor[string](), Tag: reflect.StructTag(`json:"q" ` + tag)},
			})
			r := NewRouter()
			r.GET("/dep/bool/{id}", oaDepReflectHandler(t, reqType))
			r.POST("/dep/bool/{id}", oaDepReflectHandler(t, reqType))
			doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1"})
			item := doc["paths"].(map[string]any)["/dep/bool/{id}"].(map[string]any)
			schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
			type target struct {
				name string
				node map[string]any
			}
			var nodes []target
			for _, method := range []string{"get", "post"} {
				op := item[method].(map[string]any)
				nodes = append(nodes, target{method + " operation", op})
				params := op["parameters"].([]any)
				wantParams := 1
				if method == "get" {
					wantParams = 2
				}
				if len(params) != wantParams {
					t.Fatalf("%s parameters 数量 = %d, want %d", method, len(params), wantParams)
				}
				for _, name := range []string{"id", "q"} {
					if name == "q" && method == "post" {
						continue
					}
					pm := findParam(t, params, name)
					wantIn := "path"
					if name == "q" {
						wantIn = "query"
					}
					if pm["in"] != wantIn {
						t.Errorf("%s %s.in = %v, want %s", method, name, pm["in"], wantIn)
					}
					nodes = append(nodes, target{method + " " + wantIn, pm}, target{method + " " + wantIn + " schema", pm["schema"].(map[string]any)})
				}
			}
			post := item["post"].(map[string]any)
			ref := post["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
			props := oaDepResolveRef(t, schemas, ref, "AnonymousStruct")["properties"].(map[string]any)
			for _, name := range []string{"id", "q"} {
				nodes = append(nodes, target{"body " + name, props[name].(map[string]any)})
			}
			for _, n := range nodes {
				if tc.want {
					assertDeprecatedTrue(t, n.node, n.name)
				} else {
					assertNoDeprecated(t, n.node, n.name)
				}
			}
		})
	}
}

// TestOpenAPIDeprecated_OperationFieldIndependence 验证操作与字段标记互不传播，描述保留且标签中的 \x60 还原为 Markdown 反引号。
func TestOpenAPIDeprecated_OperationFieldIndependence(t *testing.T) {
	type oaDepOperationOnlyReq struct {
		OpenAPIMeta `summary:"legacy API" description:"旧接口，请使用 /v2。" deprecated:"true"`
		Old         string `json:"old" description:"弃用，请改用 \x60new_field\x60。"`
	}
	type oaDepFieldOnlyReq struct {
		OpenAPIMeta `summary:"legacy API" description:"旧接口，请使用 /v2。"`
		Old         string `json:"old" description:"弃用，请改用 \x60new_field\x60。" deprecated:"true"`
	}
	type oaDepBothReq struct {
		OpenAPIMeta `summary:"legacy API" description:"旧接口，请使用 /v2。" deprecated:"true"`
		Old         string `json:"old" description:"弃用，请改用 \x60new_field\x60。" deprecated:"true"`
	}
	type oaDepNeitherReq struct {
		OpenAPIMeta `summary:"legacy API" description:"旧接口，请使用 /v2。" deprecated:"false"`
		Old         string `json:"old" description:"弃用，请改用 \x60new_field\x60。" deprecated:"false"`
	}
	cases := []struct {
		name          string
		reqType       reflect.Type
		wantOperation bool
		wantField     bool
	}{
		{"operation_only", reflect.TypeFor[oaDepOperationOnlyReq](), true, false},
		{"field_only", reflect.TypeFor[oaDepFieldOnlyReq](), false, true},
		{"both", reflect.TypeFor[oaDepBothReq](), true, true},
		{"neither", reflect.TypeFor[oaDepNeitherReq](), false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const wantDescription = "弃用，请改用 `new_field`。"
			field, ok := tc.reqType.FieldByName("Old")
			if !ok || field.Tag.Get("description") != wantDescription {
				t.Fatalf("StructTag.Get 应还原反引号，实际: %q", field.Tag.Get("description"))
			}
			r := NewRouter()
			r.POST("/dep/independent", oaDepReflectHandler(t, tc.reqType))
			doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1"})
			op := doc["paths"].(map[string]any)["/dep/independent"].(map[string]any)["post"].(map[string]any)
			if tc.wantOperation {
				assertDeprecatedTrue(t, op, "operation")
			} else {
				assertNoDeprecated(t, op, "operation")
			}
			if op["description"] != "旧接口，请使用 /v2。" || op["summary"] != "legacy API" {
				t.Errorf("操作描述与 summary 必须原样保留，实际: %v", op)
			}
			schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
			ref := op["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
			obj := oaDepResolveRef(t, schemas, ref, tc.reqType.Name())
			assertNoDeprecated(t, obj, "请求对象 schema")
			old := obj["properties"].(map[string]any)["old"].(map[string]any)
			if tc.wantField {
				assertDeprecatedTrue(t, old, "字段 old")
			} else {
				assertNoDeprecated(t, old, "字段 old")
			}
			if old["description"] != wantDescription {
				t.Errorf("字段 description = %q, want %q", old["description"], wantDescription)
			}
		})
	}
}

// TestOpenAPIDeprecated_RuntimeUnchanged 验证生成文档后标签开关不改变绑定、默认值、显式零值、校验失败或路由结果。
func TestOpenAPIDeprecated_RuntimeUnchanged(t *testing.T) {
	type result struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Count   int    `json:"count"`
		Enabled bool   `json:"enabled"`
	}
	cases := []struct {
		name   string
		body   string
		query  string
		path   string
		status int
		want   result
	}{
		{"defaults", `{"name":"legacy"}`, "?name=legacy", "/dep/runtime/42", http.StatusOK, result{"42", "legacy", 7, true}},
		{"explicit_zero", `{"name":"legacy","count":0,"enabled":false}`, "?name=legacy&count=0&enabled=false", "/dep/runtime/42", http.StatusOK, result{"42", "legacy", 0, false}},
		{"missing_nonzero", `{}`, "", "/dep/runtime/42", http.StatusBadRequest, result{}},
		{"not_found", `{"name":"legacy"}`, "?name=legacy", "/dep/missing/42", http.StatusNotFound, result{}},
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		for _, tc := range cases {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				var baseline string
				for _, deprecated := range []bool{false, true} {
					tag := ""
					if deprecated {
						tag = ` deprecated:"true"`
					}
					reqType := reflect.StructOf([]reflect.StructField{
						{Name: "OpenAPIMeta", Type: reflect.TypeFor[OpenAPIMeta](), Anonymous: true, Tag: reflect.StructTag(tag)},
						{Name: "ID", Type: reflect.TypeFor[string](), Tag: reflect.StructTag(`json:"id" ignore:"true"` + tag)},
						{Name: "Name", Type: reflect.TypeFor[string](), Tag: reflect.StructTag(`json:"name" nonzero:"true"` + tag)},
						{Name: "Count", Type: reflect.TypeFor[int](), Tag: reflect.StructTag(`json:"count" default:"7"` + tag)},
						{Name: "Enabled", Type: reflect.TypeFor[*bool](), Tag: reflect.StructTag(`json:"enabled" default:"true"` + tag)},
					})
					calls := 0
					fnType := reflect.FuncOf([]reflect.Type{reflect.TypeFor[context.Context](), reqType}, []reflect.Type{reflect.TypeFor[result](), reflect.TypeFor[error]()}, false)
					handler := reflect.MakeFunc(fnType, func(args []reflect.Value) []reflect.Value {
						calls++
						req := args[1]
						res := result{
							ID:      req.FieldByName("ID").String(),
							Name:    req.FieldByName("Name").String(),
							Count:   int(req.FieldByName("Count").Int()),
							Enabled: req.FieldByName("Enabled").Elem().Bool(),
						}
						return []reflect.Value{reflect.ValueOf(res), reflect.Zero(reflect.TypeFor[error]())}
					}).Interface()
					r := NewRouter()
					r.register(method, "/dep/runtime/{id}", handler, nil, nil)
					GenerateOpenAPI(r, OpenAPIInfo{Title: "Dep", Version: "1"})
					target, body := tc.path, tc.body
					if method == http.MethodGet {
						target += tc.query
						body = ""
					}
					rec := serveRequest(t, r, method, target, body)
					if rec.Code != tc.status {
						t.Fatalf("deprecated=%t: status=%d, want %d; body=%s", deprecated, rec.Code, tc.status, rec.Body.String())
					}
					wantCalls := 0
					if tc.status == http.StatusOK {
						wantCalls = 1
						var response struct {
							Data result `json:"data"`
						}
						if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
							t.Fatalf("响应 JSON 解码失败: %v", err)
						}
						if response.Data != tc.want {
							t.Errorf("deprecated=%t: data=%+v, want %+v", deprecated, response.Data, tc.want)
						}
					}
					if calls != wantCalls {
						t.Errorf("deprecated=%t: handler calls=%d, want %d", deprecated, calls, wantCalls)
					}
					if !deprecated {
						baseline = rec.Body.String()
					} else if rec.Body.String() != baseline {
						t.Errorf("标签不应改变响应: got %s, want %s", rec.Body.String(), baseline)
					}
				}
			})
		}
	}
}

// ========== 通配尾段 {name...} 与 KeepRawBody ==========

type oaCatchAllReq struct {
	X    string `json:"x"`
	Rest string `json:"rest"`
}

// TestOpenAPICatchAllPathParam 验证通配段的 OpenAPI 呈现：路径模板 {name...} 转为 {name}（paths 中不残留 "..."），
// 通配参数以 in=path、required=true 声明（OpenAPI 3.0 要求 path 参数必填），
// 运行时通配语义写入 description；前置必选参数同为 required=true；根路径通配 /{rest...} 转为 /{rest}。
func TestOpenAPICatchAllPathParam(t *testing.T) {
	cases := []struct {
		route    string
		template string
		required map[string]bool
	}{
		{"/proxy/{rest...}", "/proxy/{rest}", map[string]bool{"rest": true}},
		{"/a/{x}/{rest...}", "/a/{x}/{rest}", map[string]bool{"x": true, "rest": true}},
		{"/{rest...}", "/{rest}", map[string]bool{"rest": true}},
	}
	for _, c := range cases {
		t.Run(c.route, func(t *testing.T) {
			r := NewRouter()
			r.GET(c.route, func(_ context.Context, req oaCatchAllReq) (oaCatchAllReq, error) { return req, nil })
			doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
			paths := doc["paths"].(map[string]any)
			for k := range paths {
				if strings.Contains(k, "...") {
					t.Fatalf("path template should not contain '...', got %q", k)
				}
			}
			item, ok := paths[c.template].(map[string]any)
			if !ok {
				t.Fatalf("%s missing from paths, got: %v", c.template, paths)
			}
			params, _ := item["get"].(map[string]any)["parameters"].([]any)
			for name, wantRequired := range c.required {
				pm := findParam(t, params, name)
				if pm["in"] != "path" {
					t.Errorf("%s.in = %v, want path", name, pm["in"])
				}
				if got, _ := pm["required"].(bool); got != wantRequired {
					t.Errorf("%s.required = %v, want %v", name, got, wantRequired)
				}
			}
			rest := findParam(t, params, "rest")
			if description, _ := rest["description"].(string); !strings.Contains(description, "通配尾段") {
				t.Errorf("rest.description = %q, want catch-all note", description)
			}
		})
	}
}

// TestGenerateOpenAPI_PathConflictPanic 锁死运行期可共存但归一化后落到同一
// OpenAPI path+method 的原始模板必须显式 panic，不能静默覆盖任一 operation。
func TestGenerateOpenAPI_PathConflictPanic(t *testing.T) {
	cases := []struct {
		name   string
		routes []string
		want   []string
	}{
		{
			name:   "必选段与通配尾段",
			routes: []string{"/file/{path}", "/file/{path...}"},
			want:   []string{"OpenAPI path conflict", "GET /file/{path...}", "GET /file/{path}", "both map to GET /file/{path}"},
		},
	}
	type req struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	type res struct{}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := NewRouter()
			for _, route := range c.routes {
				r.GET(route, func(_ context.Context, _ req) (res, error) { return res{}, nil })
			}
			expectPanicContains(t, c.want, func() {
				GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
			})
		})
	}
}

// TestGenerateOpenAPI_DuplicateRawTemplateNoPanic 锁死相同原始模板重复遍历不误报：
// 只有不同原始模板归一化撞键才 panic，同一模板重复出现仍可正常生成。
func TestGenerateOpenAPI_DuplicateRawTemplateNoPanic(t *testing.T) {
	type req struct {
		Name string `json:"name"`
	}
	r := NewRouter()
	r.GET("/merge/{name}", func(_ context.Context, _ req) (struct{}, error) { return struct{}{}, nil })
	if len(r.routes) != 1 {
		t.Fatalf("route count = %d, want 1", len(r.routes))
	}
	r.routes = append(r.routes, r.routes[0])

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	paths := doc["paths"].(map[string]any)
	if _, ok := paths["/merge/{name}"]; !ok {
		t.Fatalf("duplicate unchanged template should still generate /merge/{name}, got %v", paths)
	}
}

type oaRawReq struct {
	KeepRawBody
	Rest string `json:"rest"`
	Sig  string `json:"sig" nonzero:"true"`
}

type oaPlainReq struct {
	Rest string `json:"rest"`
	Sig  string `json:"sig" nonzero:"true"`
}

type oaRawRes struct {
	OK bool `json:"ok"`
}

// TestOpenAPIKeepRawBody 验证 KeepRawBody 路由的 OpenAPI 输出：POST/PUT/PATCH 下非路径字段输出为 query 参数
// （nonzero → required），requestBody 恰为 {"content":{"*/*":{"schema":{}}}}，不从 Req 推导 schema，
// components.schemas 不出现 KeepRawBody 与 Req 类型；GET 下嵌入与否的 parameters 完全一致且均无 requestBody。
func TestOpenAPIKeepRawBody(t *testing.T) {
	wantBody := map[string]any{"content": map[string]any{"*/*": map[string]any{"schema": map[string]any{}}}}
	cases := []struct {
		method   string
		register func(*Router, string, any, ...MiddlewareHandler)
	}{
		{http.MethodPost, (*Router).POST},
		{http.MethodPut, (*Router).PUT},
		{http.MethodPatch, (*Router).PATCH},
	}
	for _, c := range cases {
		t.Run(c.method, func(t *testing.T) {
			r := NewRouter()
			c.register(r, "/hook/{rest...}", func(_ context.Context, _ oaRawReq) (oaRawRes, error) { return oaRawRes{}, nil })
			doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
			op := doc["paths"].(map[string]any)["/hook/{rest}"].(map[string]any)[strings.ToLower(c.method)].(map[string]any)
			params, _ := op["parameters"].([]any)
			if len(params) != 2 {
				t.Fatalf("expected 2 parameters (rest path + sig query), got %v", params)
			}
			if rest := findParam(t, params, "rest"); rest["in"] != "path" {
				t.Errorf("rest.in = %v, want path", rest["in"])
			}
			sig := findParam(t, params, "sig")
			if sig["in"] != "query" || sig["required"] != true {
				t.Errorf("sig should be required query param, got %v", sig)
			}
			if !reflect.DeepEqual(op["requestBody"], wantBody) {
				t.Fatalf("requestBody = %v, want %v", op["requestBody"], wantBody)
			}
			schemas, _ := doc["components"].(map[string]any)["schemas"].(map[string]any)
			for name := range schemas {
				if strings.Contains(name, "KeepRawBody") || name == "oaRawReq" {
					t.Errorf("components.schemas should not contain %q", name)
				}
			}
		})
	}

	t.Run("GET嵌入与未嵌入一致", func(t *testing.T) {
		gen := func(handler any) map[string]any {
			r := NewRouter()
			r.GET("/hook/{rest...}", handler)
			doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
			return doc["paths"].(map[string]any)["/hook/{rest}"].(map[string]any)["get"].(map[string]any)
		}
		raw := gen(func(_ context.Context, _ oaRawReq) (oaRawRes, error) { return oaRawRes{}, nil })
		plain := gen(func(_ context.Context, _ oaPlainReq) (oaRawRes, error) { return oaRawRes{}, nil })
		if !reflect.DeepEqual(raw["parameters"], plain["parameters"]) {
			t.Fatalf("GET parameters differ:\nraw:   %v\nplain: %v", raw["parameters"], plain["parameters"])
		}
		if _, ok := raw["requestBody"]; ok {
			t.Fatalf("GET with KeepRawBody should have no requestBody, got %v", raw["requestBody"])
		}
	})
}

// ---- JSON 字段名与 encoding/json 一致（DOC-03） ----

type oaJSONNameUploadReq struct {
	Q    string                `form:"q" json:"keyword"`
	File *multipart.FileHeader `form:"file"`
	Skip string                `form:"-"`
	Ign  string                `form:"ign" ignore:"true"`
}

func oaJSONNameGet(_ context.Context, _ oaJSONNameReq) (oaJSONNameRes, error) {
	return oaJSONNameRes{}, nil
}

func oaJSONNameUpload(_ context.Context, _ oaJSONNameUploadReq) (oaJSONNameRes, error) {
	return oaJSONNameRes{}, nil
}

func oaJSONNameUploadEcho(_ context.Context, _ struct{}) (oaJSONNameUploadReq, error) {
	return oaJSONNameUploadReq{}, nil
}

// oaSortedKeys 返回 map 的有序键列表，便于整体比较属性集合
func oaSortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestGenerateOpenAPI_JSONBodyUsesEncodingJSONNames 锁死 application/json 请求体 schema 的属性集合
// 与 encoding/json 实际键集合一致（以 json.Marshal 为判据，并同时比对显式期望）：json 名优先于 form 名，
// json:"-" 排除、json:"-," 名为 "-"、无 json 名回退字段名、保留字符名按 Go 1.27 encoding/json 规则解析
// （json:"a'b" 解析为标识符前缀 "a"）、form:"-" 不影响 JSON，
// 带 json 名的嵌入为嵌套对象；嵌套结构体同样按 json 名，
// required 按 json 名输出；带 json 名的值嵌入其值类型 default 仍展示。query 参数保持 form 优先绑定名。
func TestGenerateOpenAPI_JSONBodyUsesEncodingJSONNames(t *testing.T) {
	r := NewRouter()
	r.POST("/oa-json/names", oaJSONNamePost)
	r.GET("/oa-json/names", oaJSONNameGet)
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "T", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	post := doc["paths"].(map[string]any)["/oa-json/names"].(map[string]any)["post"].(map[string]any)
	ref := post["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	obj := oaDepResolveRef(t, schemas, ref, "oaJSONNameReq")
	props := obj["properties"].(map[string]any)

	sample := oaJSONNameReq{Q: "1", H: "1", Dash: "1", Plain: "1", Opt: "1", Bad: "1", Hidden: "1"}
	sample.Inner, sample.Nested.V = "1", "1"
	raw, err := json.Marshal(sample)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var marshaled map[string]any
	if err := json.Unmarshal(raw, &marshaled); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	want := []string{"-", "Opt", "Plain", "a", "base", "hidden", "keyword", "nested"}
	if got := oaSortedKeys(marshaled); !reflect.DeepEqual(got, want) {
		t.Fatalf("encoding/json 键集合 = %v, want %v", got, want)
	}
	if got := oaSortedKeys(props); !reflect.DeepEqual(got, want) {
		t.Fatalf("requestBody 属性 = %v, want %v（应与 encoding/json 一致）", got, want)
	}
	if !reflect.DeepEqual(obj["required"], []any{"keyword"}) {
		t.Fatalf("required = %v, want [keyword]", obj["required"])
	}
	nested := oaDepResolveRef(t, schemas, props["nested"].(map[string]any), "oaJSONNameNested")["properties"].(map[string]any)
	if got := oaSortedKeys(nested); !reflect.DeepEqual(got, []string{"value"}) {
		t.Fatalf("嵌套结构体属性 = %v, want [value]", got)
	}
	baseRef := map[string]any{"$ref": props["base"].(map[string]any)["$ref"]}
	base := oaDepResolveRef(t, schemas, baseRef, "oaJSONNameBase")["properties"].(map[string]any)
	if inner := base["inner"].(map[string]any); inner["default"] != "x" {
		t.Fatalf("带 json 名的值嵌入字段 default = %v, want x", inner["default"])
	}

	get := doc["paths"].(map[string]any)["/oa-json/names"].(map[string]any)["get"].(map[string]any)
	queryNames := map[string]bool{}
	for _, p := range get["parameters"].([]any) {
		queryNames[p.(map[string]any)["name"].(string)] = true
	}
	for _, name := range []string{"q", "h", "p"} {
		if !queryNames[name] {
			t.Errorf("query 参数缺少 form 绑定名 %q，实际: %v", name, queryNames)
		}
	}
	for _, name := range []string{"hidden", "-", "Plain"} {
		if queryNames[name] {
			t.Errorf("query 参数不应出现 %q，实际: %v", name, queryNames)
		}
	}
}

// TestGenerateOpenAPI_MultipartKeepsFormNames 锁死 multipart/form-data 顶层请求体仍按 form 绑定名生成
// （form:"-" 与 ignore:"true" 字段不输出），且同一类型作为 JSON 响应时另行注册为按 json 名的独立 schema
// （form:"-" 不影响 JSON，字段名 Skip 照常输出），二者互不覆盖：
// 请求角色取裸名，响应角色固定为 <Type>Response。
func TestGenerateOpenAPI_MultipartKeepsFormNames(t *testing.T) {
	r := NewRouter()
	r.GET("/oa-json/upload", oaJSONNameUploadEcho)
	r.POST("/oa-json/upload", oaJSONNameUpload)
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "T", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	paths := doc["paths"].(map[string]any)["/oa-json/upload"].(map[string]any)

	post := paths["post"].(map[string]any)
	ref := post["requestBody"].(map[string]any)["content"].(map[string]any)["multipart/form-data"].(map[string]any)["schema"].(map[string]any)
	formProps := oaDepResolveRef(t, schemas, ref, "oaJSONNameUploadReq")["properties"].(map[string]any)
	if got := oaSortedKeys(formProps); !reflect.DeepEqual(got, []string{"file", "q"}) {
		t.Fatalf("multipart 属性 = %v, want [file q]", got)
	}

	jsonProps := schemas["oaJSONNameUploadReqResponse"].(map[string]any)["properties"].(map[string]any)
	if got := oaSortedKeys(jsonProps); !reflect.DeepEqual(got, []string{"File", "Skip", "keyword"}) {
		t.Fatalf("JSON 响应属性 = %v, want [File Skip keyword]", got)
	}
	get := paths["get"].(map[string]any)
	respRef := get["responses"].(map[string]any)["200"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	wrapper := oaDepResolveRef(t, schemas, respRef, "Response_oaJSONNameUploadReq")
	data := wrapper["properties"].(map[string]any)["data"].(map[string]any)
	if data["$ref"] != "#/components/schemas/oaJSONNameUploadReqResponse" {
		t.Fatalf("响应 data 应引用 JSON 命名的响应 schema，实际: %v", data)
	}
}

type oaJFInt int

type OAJFExported struct {
	E    string
	Name string
	X    string `json:"T"`
}

type oaJFPtrHidden struct {
	H string `json:"h"`
}

type OAJFLeaf struct {
	L      string
	Deeper string
}

type oaJFMid1 struct{ OAJFLeaf }

type oaJFMid2 struct{ OAJFLeaf }

type OAJFSelfRec struct {
	*OAJFSelfRec
	R string
	T string
}

// oaJFComplex 覆盖 encoding/json 字段选择的其余分支：导出指针嵌入展开、未导出非 struct 嵌入与未导出字段
// 跳过、未导出值类型 struct 嵌入展开、同一类型经两条同深度路径嵌入时双双丢弃、自引用嵌入不重复展开、
// 浅层字段遮蔽深层同名字段、同深度同名时带标签者胜出；未导出指针嵌入不展开（框架约定的差异，
// 其指针为 nil 时 encoding/json 同样不输出其字段，故仍可与 json.Marshal 比对）
type oaJFComplex struct {
	*OAJFExported
	*oaJFPtrHidden
	oaJFInt
	hidden string
	oaJFMid1
	oaJFMid2
	OAJFSelfRec
	Name string
}

// TestJSONFields_MatchesEncodingJSON 锁死 jsonFields 与 encoding/json 实际输出键一致（以 json.Marshal 为判据），
// 且结果按声明顺序（索引路径字典序）排列：E、T（带标签的 X 胜过同深度无标签的 T）、R、Name；
// OAJFLeaf 的 L/Deeper 因同深度重复嵌入被丢弃，未导出指针嵌入的 h 不出现。
func TestJSONFields_MatchesEncodingJSON(t *testing.T) {
	var got []string
	for _, jf := range jsonFields(reflect.TypeOf(oaJFComplex{})) {
		got = append(got, jf.name)
	}
	if want := []string{"E", "T", "R", "Name"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("jsonFields = %v, want %v", got, want)
	}
	v := oaJFComplex{OAJFExported: &OAJFExported{}, hidden: "h"}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	sorted := append([]string(nil), got...)
	sort.Strings(sorted)
	if keys := oaSortedKeys(m); !reflect.DeepEqual(keys, sorted) {
		t.Fatalf("encoding/json 键 = %v, jsonFields = %v", keys, sorted)
	}
}

// TestIndexLess 锁死索引路径按字典序比较，前缀较短者在前，相等时为 false
func TestIndexLess(t *testing.T) {
	cases := []struct {
		a, b []int
		want bool
	}{
		{[]int{0}, []int{1}, true},
		{[]int{1}, []int{0, 5}, false},
		{[]int{0}, []int{0, 1}, true},
		{[]int{0, 1}, []int{0}, false},
		{[]int{2, 3}, []int{2, 3}, false},
	}
	for _, c := range cases {
		if got := indexLess(c.a, c.b); got != c.want {
			t.Errorf("indexLess(%v, %v) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// TestGenerateOpenAPI_RoleSplitConstraints 锁死请求/响应角色隔离：同一类型同时作 Req 与 Res 时生成两份
// schema——请求变体的 default/nonzero 约束生效，但 JSON body 的 time_format 不生效（恒为 date-time）；
// 响应变体一律不读请求侧标签，时间同样为 date-time 字符串，不输出 required 与 default。
func TestGenerateOpenAPI_RoleSplitConstraints(t *testing.T) {
	type roleSplitBody struct {
		At      time.Time    `json:"at" time_format:"unix" nonzero:"true"`
		Note    string       `json:"note" default:"n"`
		Days    []time.Time  `json:"days" time_format:"unix"`
		PtrDays []*time.Time `json:"ptrDays" time_format:"unixmilli"`
	}
	type roleSplitReq struct {
		Body roleSplitBody `json:"body"`
	}
	type roleSplitRes struct {
		Body roleSplitBody `json:"body"`
	}

	r := NewRouter()
	r.POST("/role-split", func(context.Context, roleSplitReq) (roleSplitRes, error) {
		return roleSplitRes{}, nil
	})
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "role", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)

	reqSchema, ok := schemas["roleSplitBody"].(map[string]any)
	if !ok {
		t.Fatalf("请求变体 schema roleSplitBody 缺失")
	}
	reqProps := reqSchema["properties"].(map[string]any)
	if at := reqProps["at"].(map[string]any); at["type"] != "string" || at["format"] != "date-time" {
		t.Errorf("JSON body 的 time_format 不生效，应为 date-time: got %v", at)
	}
	if required := reqSchema["required"]; !reflect.DeepEqual(required, []any{"at"}) {
		t.Errorf("请求侧 required = %v, want [at]", required)
	}
	if note := reqProps["note"].(map[string]any); note["default"] != "n" {
		t.Errorf("请求侧 default 应展示: got %v", note)
	}
	// JSON body 的容器时间元素同样按 encoding/json 描述为 date-time。
	if items := reqProps["days"].(map[string]any)["items"].(map[string]any); items["type"] != "string" {
		t.Errorf("JSON body []time.Time 元素应为 date-time: got %v", items)
	}
	ptrItems := reqProps["ptrDays"].(map[string]any)["items"].(map[string]any)
	if ptrItems["type"] != "string" || ptrItems["nullable"] != true {
		t.Errorf("JSON body []*time.Time 元素应为 nullable date-time: got %v", ptrItems)
	}

	resSchema, ok := schemas["roleSplitBodyResponse"].(map[string]any)
	if !ok {
		t.Fatalf("响应变体 schema roleSplitBodyResponse 缺失")
	}
	resProps := resSchema["properties"].(map[string]any)
	if at := resProps["at"].(map[string]any); at["type"] != "string" || at["format"] != "date-time" {
		t.Errorf("响应侧 time_format 不参与：应为 date-time 字符串: got %v", at)
	}
	if required, has := resSchema["required"]; has {
		t.Errorf("响应侧不应输出 required: got %v", required)
	}
	if note := resProps["note"].(map[string]any); note["default"] != nil {
		t.Errorf("响应侧不应展示 default: got %v", note)
	}
	if items := resProps["days"].(map[string]any)["items"].(map[string]any); items["type"] != "string" {
		t.Errorf("响应侧 []time.Time 元素应为 date-time 字符串: got %v", items)
	}
}

// TestGenerateOpenAPI_ResInertTagsIgnored 锁死 Res 上的请求侧约束标签不进入文档：
// form 不改响应键名，default/nonzero/time_format 均无效果。
func TestGenerateOpenAPI_ResInertTagsIgnored(t *testing.T) {
	type inertRes struct {
		Q       string    `json:"q" form:"q_alias" nonzero:"true"`
		Size    int       `json:"size" default:"7" nonzero:"true"`
		Changed time.Time `json:"changed" time_format:"unix"`
	}
	type inertReq struct {
		ID int `json:"id"`
	}

	r := NewRouter()
	r.GET("/inert", func(context.Context, inertReq) (inertRes, error) { return inertRes{}, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "inert", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)

	resSchema, ok := schemas["inertResResponse"].(map[string]any)
	if !ok {
		t.Fatalf("响应变体 schema inertResResponse 缺失")
	}
	props := resSchema["properties"].(map[string]any)
	if _, has := props["q_alias"]; has {
		t.Errorf("form 标签不应改变响应键名: got %v", props)
	}
	if _, has := props["q"]; !has {
		t.Errorf("响应键名应取 json 名 q: got %v", props)
	}
	if _, has := resSchema["required"]; has {
		t.Errorf("响应侧不应输出 required: got %v", resSchema["required"])
	}
	if _, has := props["size"].(map[string]any)["default"]; has {
		t.Errorf("响应侧不应展示 default: got %v", props["size"])
	}
	if changed := props["changed"].(map[string]any); changed["type"] != "string" || changed["format"] != "date-time" {
		t.Errorf("响应侧时间应恒为 date-time: got %v", changed)
	}
}

// TestGenerateOpenAPI_DefaultSkipsPointerToSlice 锁死 default 支持范围：
// *[]T 等“指针包裹容器”不支持 default——schema 不展示 default；
// 同时 nonzero 字段仍推断为 required（与运行期未填充而校验失败一致）。
func TestGenerateOpenAPI_DefaultSkipsPointerToSlice(t *testing.T) {
	type oaPtrSliceDefaultReq struct {
		V *[]int `json:"v" default:"1,2"`
		N *[]int `json:"n" nonzero:"true" default:"1,2"`
	}
	type oaPtrSliceDefaultRes struct{}

	r := NewRouter()
	r.POST("/ptr-slice-default", func(_ context.Context, _ oaPtrSliceDefaultReq) (oaPtrSliceDefaultRes, error) {
		return oaPtrSliceDefaultRes{}, nil
	})
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	obj := schemas["oaPtrSliceDefaultReq"].(map[string]any)
	props := obj["properties"].(map[string]any)
	if _, has := props["v"].(map[string]any)["default"]; has {
		t.Fatalf("*[]int default must not be displayed: %v", props["v"])
	}
	if _, has := props["n"].(map[string]any)["default"]; has {
		t.Fatalf("*[]int + nonzero default must not be displayed: %v", props["n"])
	}
	if !reflect.DeepEqual(obj["required"], []any{"n"}) {
		t.Fatalf("required = %v, want [n]", obj["required"])
	}
}

// TestGenerateOpenAPI_QuerySkipsNonBindableContainers 锁死 GET query 参数过滤：
// 仅标量、标量指针与标量切片参与生成；数组、指针包裹容器、多层切片与 []Struct
// 在运行时不会被绑定，不能出现在文档中。
func TestGenerateOpenAPI_QuerySkipsNonBindableContainers(t *testing.T) {
	type oaQInner struct {
		A string `json:"a"`
	}
	type oaQueryFilterReq struct {
		Items     []oaQInner `json:"items"`
		Arr       [2]int     `json:"arr"`
		PtrSlice  *[]int     `json:"ptrSlice"`
		PtrArr    *[2]int    `json:"ptrArr"`
		Multi     [][]int    `json:"multi"`
		Slice     []int      `json:"slice"`
		At        time.Time  `json:"at" time_format:"unix"`
		PtrScalar *int       `json:"ptrScalar"`
	}
	type oaQueryFilterRes struct{}

	r := NewRouter()
	r.GET("/query-filter", func(_ context.Context, _ oaQueryFilterReq) (oaQueryFilterRes, error) {
		return oaQueryFilterRes{}, nil
	})
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	op := doc["paths"].(map[string]any)["/query-filter"].(map[string]any)["get"].(map[string]any)
	names := map[string]bool{}
	for _, p := range op["parameters"].([]any) {
		names[p.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"slice", "at", "ptrScalar"} {
		if !names[want] {
			t.Errorf("bindable query param %q missing, got: %v", want, names)
		}
	}
	for _, bad := range []string{"items", "arr", "ptrSlice", "ptrArr", "multi"} {
		if names[bad] {
			t.Errorf("non-bindable query param %q must be skipped, got: %v", bad, names)
		}
	}
}

// TestGenerateOpenAPI_JSONNamedEmbedRequired 锁死带 json 名匿名嵌入的 required 推断：
// 扁平化 nonzero 子字段无法由默认值满足时，父级必须把该嵌入属性声明为 required
// （运行期省略整个嵌入对象仍会执行扁平校验）；有 default 可满足时保持可选。
func TestGenerateOpenAPI_JSONNamedEmbedRequired(t *testing.T) {
	type OaEmbReqBase struct {
		Name string `json:"name" nonzero:"true"`
	}
	type OaEmbDefaultBase struct {
		Name string `json:"name" nonzero:"true" default:"x"`
	}
	type oaEmbRequiredReq struct {
		OaEmbReqBase `json:"base"`
	}
	type oaEmbOptionalReq struct {
		OaEmbDefaultBase `json:"base"`
	}
	type oaEmbPtrReq struct {
		*OaEmbReqBase `json:"base"`
	}
	type oaEmbWrap struct {
		OaEmbReqBase `json:"base"`
	}
	type oaEmbNestedReq struct {
		oaEmbWrap
	}
	type oaEmbRes struct{}

	r := NewRouter()
	r.POST("/emb-required", func(_ context.Context, _ oaEmbRequiredReq) (oaEmbRes, error) { return oaEmbRes{}, nil })
	r.POST("/emb-optional", func(_ context.Context, _ oaEmbOptionalReq) (oaEmbRes, error) { return oaEmbRes{}, nil })
	r.POST("/emb-ptr", func(_ context.Context, _ oaEmbPtrReq) (oaEmbRes, error) { return oaEmbRes{}, nil })
	r.POST("/emb-nested", func(_ context.Context, _ oaEmbNestedReq) (oaEmbRes, error) { return oaEmbRes{}, nil })

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	for _, name := range []string{"oaEmbRequiredReq", "oaEmbPtrReq", "oaEmbNestedReq"} {
		obj := schemas[name].(map[string]any)
		if !reflect.DeepEqual(obj["required"], []any{"base"}) {
			t.Errorf("%s required = %v, want [base]", name, obj["required"])
		}
	}
	if _, has := schemas["oaEmbOptionalReq"].(map[string]any)["required"]; has {
		t.Errorf("嵌入子字段可由 default 满足时不应标记 required: %v", schemas["oaEmbOptionalReq"])
	}

	// 文档与运行期一致：省略嵌入对象在 required 场景返回 400，在 default 场景返回 200。
	if rec := serveRequest(t, r, http.MethodPost, "/emb-required", "{}"); rec.Code != http.StatusBadRequest {
		t.Fatalf("emb-required: expected 400, got %d; body=%s", rec.Code, rec.Body.String())
	}
	if rec := serveRequest(t, r, http.MethodPost, "/emb-nested", "{}"); rec.Code != http.StatusBadRequest {
		t.Fatalf("emb-nested: expected 400, got %d; body=%s", rec.Code, rec.Body.String())
	}
	if rec := serveRequest(t, r, http.MethodPost, "/emb-optional", "{}"); rec.Code != http.StatusOK {
		t.Fatalf("emb-optional: expected 200 (default satisfies), got %d; body=%s", rec.Code, rec.Body.String())
	}
}

type oaTextBlob []byte

func (oaTextBlob) MarshalText() ([]byte, error) { return []byte("x"), nil }

type oaPtrJSONBlob []byte

func (*oaPtrJSONBlob) MarshalJSON() ([]byte, error) { return []byte(`""`), nil }

// TestIsJSONByteSlice 锁死 byte slice 识别：默认 []byte/named byte slice 为 true；
// json.RawMessage、自定义 MarshalJSON/MarshalText、非 byte 元素/固定数组为 false。
func TestIsJSONByteSlice(t *testing.T) {
	type oaBlob []byte
	cases := []struct {
		name string
		typ  reflect.Type
		want bool
	}{
		{"[]byte", reflect.TypeOf([]byte(nil)), true},
		{"[]uint8", reflect.TypeOf([]uint8(nil)), true},
		{"named byte slice", reflect.TypeOf(oaBlob(nil)), true},
		{"json.RawMessage", reflect.TypeOf(json.RawMessage(nil)), false},
		{"text marshaler", reflect.TypeOf(oaTextBlob(nil)), false},
		{"pointer json marshaler", reflect.TypeOf(oaPtrJSONBlob(nil)), false},
		{"[]int", reflect.TypeOf([]int(nil)), false},
		{"[2]byte", reflect.TypeOf([2]byte{}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isJSONByteSlice(tc.typ); got != tc.want {
				t.Fatalf("isJSONByteSlice(%v) = %v, want %v", tc.typ, got, tc.want)
			}
		})
	}
}

// TestGenerateOpenAPI_JSONBodyByteSlice 锁死 []byte 的 Req/Res 拆分：
// 请求侧（JSON 与 query/form）是字节数组（items 0..255），默认 JSON 响应是 base64 字符串。
func TestGenerateOpenAPI_JSONBodyByteSlice(t *testing.T) {
	type oaByteReq struct {
		Data []byte `json:"data"`
	}
	type oaByteRes struct {
		Data []byte `json:"data"`
	}
	r := NewRouter()
	r.POST("/bytes", func(_ context.Context, _ oaByteReq) (oaByteRes, error) { return oaByteRes{}, nil })
	r.GET("/bytes", func(_ context.Context, _ oaByteReq) (oaByteRes, error) { return oaByteRes{}, nil })

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Bytes", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	reqData := schemas["oaByteReq"].(map[string]any)["properties"].(map[string]any)["data"].(map[string]any)
	resData := schemas["oaByteResResponse"].(map[string]any)["properties"].(map[string]any)["data"].(map[string]any)

	if reqData["type"] != "array" {
		t.Fatalf("request []byte schema = %v, want array", reqData)
	}
	reqItems := reqData["items"].(map[string]any)
	if reqItems["type"] != "integer" || reqItems["minimum"] != 0 || reqItems["maximum"] != 255 {
		t.Fatalf("request []byte items = %v, want integer 0..255", reqItems)
	}
	if resData["type"] != "string" || resData["format"] != "byte" {
		t.Fatalf("response []byte schema = %v, want {type:string, format:byte}", resData)
	}

	// query 绑定按逐元素 uint8 处理，schema 同样是 0..255 的整数数组。
	get := doc["paths"].(map[string]any)["/bytes"].(map[string]any)["get"].(map[string]any)
	param := get["parameters"].([]any)[0].(map[string]any)["schema"].(map[string]any)
	if param["type"] != "array" {
		t.Fatalf("query []byte schema = %v, want array", param)
	}
	items := param["items"].(map[string]any)
	if items["type"] != "integer" || items["maximum"] != 255 {
		t.Fatalf("query []byte items = %v, want integer 0..255", items)
	}
}

// TestGenerateOpenAPI_NamedByteSlice 锁死命名 []byte 类型：请求侧仍是字节数组，
// 默认 JSON 响应与精确 []byte 一样是 base64。
func TestGenerateOpenAPI_NamedByteSlice(t *testing.T) {
	type oaNamedBlob []byte
	type oaNamedBlobReq struct {
		Data oaNamedBlob `json:"data"`
	}
	type oaNamedBlobRes struct {
		Data oaNamedBlob `json:"data"`
	}
	r := NewRouter()
	r.POST("/named-blob", func(_ context.Context, req oaNamedBlobReq) (oaNamedBlobRes, error) {
		return oaNamedBlobRes(req), nil
	})
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "NamedBlob", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	reqData := schemas["oaNamedBlobReq"].(map[string]any)["properties"].(map[string]any)["data"].(map[string]any)
	resData := schemas["oaNamedBlobResResponse"].(map[string]any)["properties"].(map[string]any)["data"].(map[string]any)
	if reqData["type"] != "array" {
		t.Fatalf("named request []byte = %v, want array", reqData)
	}
	if resData["type"] != "string" || resData["format"] != "byte" {
		t.Fatalf("named response []byte = %v, want string/byte", resData)
	}
	rec := serveRequest(t, r, http.MethodPost, "/named-blob", `{"data":[104,101,108,108,111]}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data":"aGVsbG8="`) {
		t.Fatalf("named []byte response = %d %s, want base64 aGVsbG8=", rec.Code, rec.Body.String())
	}
}

// TestGenerateOpenAPI_ByteSliceDefault 锁死 []byte default 的请求侧表示：
// 运行时 default 语法是逗号分隔的 uint8，请求 schema 展示对应的字节数组；
// 默认 JSON 响应仍按 encoding/json 输出 base64。
func TestGenerateOpenAPI_ByteSliceDefault(t *testing.T) {
	type oaByteDefaultReq struct {
		Data []byte `json:"data" default:"1,2"`
	}
	type oaByteDefaultRes struct {
		Data []byte `json:"data"`
	}
	r := NewRouter()
	r.POST("/byte-default", func(_ context.Context, req oaByteDefaultReq) (oaByteDefaultRes, error) {
		return oaByteDefaultRes(req), nil
	})
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "ByteDefault", Version: "1"})
	props := doc["components"].(map[string]any)["schemas"].(map[string]any)["oaByteDefaultReq"].(map[string]any)["properties"].(map[string]any)
	if got := props["data"].(map[string]any)["default"]; !reflect.DeepEqual(got, []any{int64(1), int64(2)}) {
		t.Fatalf("[]byte request default = %#v, want [1 2]", got)
	}
	rec := serveRequest(t, r, http.MethodPost, "/byte-default", `{}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data":"AQI="`) {
		t.Fatalf("[]byte default 运行时响应 = %d %s, want base64 AQI=", rec.Code, rec.Body.String())
	}
}

// TestGenerateOpenAPI_MultipartFlatFieldsOnly 锁死 multipart 顶层 schema 只包含
// bindValues 实际可写入的扁平字段：命名 struct/map/数组不进入 schema，文件字段保留。
func TestGenerateOpenAPI_MultipartFlatFieldsOnly(t *testing.T) {
	type oaFlatNested struct {
		City string `json:"city"`
	}
	type oaFlatReq struct {
		Title  string                `json:"title"`
		Nested oaFlatNested          `json:"nested"`
		Meta   map[string]string     `json:"meta"`
		Arr    [2]int                `json:"arr"`
		File   *multipart.FileHeader `json:"file"`
	}
	r := NewRouter()
	r.POST("/flat-upload", func(_ context.Context, _ oaFlatReq) (oaFileUploadRes, error) {
		return oaFileUploadRes{}, nil
	})
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Flat", Version: "1"})
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	props := schemas["oaFlatReq"].(map[string]any)["properties"].(map[string]any)
	if got := oaSortedKeys(props); !reflect.DeepEqual(got, []string{"file", "title"}) {
		t.Fatalf("multipart 属性 = %v, want [file title]", got)
	}
}

// TestGenerateOpenAPI_DefaultValueValidation 锁死 default 值的文档/运行时一致性：
// 非法值不展示 default（NaN 也不能出现在文档中）；字符串按运行时规则 Trim；
// 零值 default 不能满足 nonzero，required 与 requestBody.required 必须与运行时 400 对齐。
func TestGenerateOpenAPI_DefaultValueValidation(t *testing.T) {
	type oaDefaultValidationReq struct {
		BadInt   int     `json:"badInt" default:"abc"`
		BadBool  bool    `json:"badBool" default:"yes"`
		BadFloat float64 `json:"badFloat" default:"NaN"`
		BadSlice []int   `json:"badSlice" default:"1,x"`
		SpaceStr string  `json:"spaceStr" default:"  x  "`
		ZeroNN   int     `json:"zeroNN" nonzero:"true" default:"0"`
		EmptyNN  string  `json:"emptyNN" nonzero:"true" default:""`
		BadNN    int     `json:"badNN" nonzero:"true" default:"abc"`
		GoodNN   int     `json:"goodNN" nonzero:"true" default:"1"`
	}
	type oaDefaultValidationRes struct{}
	r := NewRouter()
	r.POST("/default-validation", func(_ context.Context, _ oaDefaultValidationReq) (oaDefaultValidationRes, error) {
		return oaDefaultValidationRes{}, nil
	})
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Default", Version: "1"})
	if _, err := json.Marshal(doc); err != nil {
		t.Fatalf("非法 default 不应让文档不可序列化: %v", err)
	}

	obj := doc["components"].(map[string]any)["schemas"].(map[string]any)["oaDefaultValidationReq"].(map[string]any)
	props := obj["properties"].(map[string]any)
	for _, name := range []string{"badInt", "badBool", "badFloat", "badSlice", "badNN"} {
		if _, has := props[name].(map[string]any)["default"]; has {
			t.Errorf("%s 的非法 default 不应展示: %v", name, props[name])
		}
	}
	if got := props["spaceStr"].(map[string]any)["default"]; got != "x" {
		t.Errorf("spaceStr.default = %v, want x（运行时 TrimSpace）", got)
	}
	if got := props["zeroNN"].(map[string]any)["default"]; got != int64(0) {
		t.Errorf("zeroNN.default = %v, want 0", got)
	}
	if got, has := props["emptyNN"].(map[string]any)["default"]; !has || got != "" {
		t.Errorf("emptyNN.default = %v, want 空字符串", got)
	}
	if got := props["goodNN"].(map[string]any)["default"]; got != int64(1) {
		t.Errorf("goodNN.default = %v, want 1", got)
	}

	required := map[string]bool{}
	if list, ok := obj["required"].([]any); ok {
		for _, name := range list {
			required[name.(string)] = true
		}
	}
	for _, name := range []string{"zeroNN", "emptyNN", "badNN"} {
		if !required[name] {
			t.Errorf("%s 无法被 default 满足 nonzero，应在 required 中: %v", name, required)
		}
	}
	if required["goodNN"] {
		t.Errorf("goodNN 的 default 满足 nonzero，不应 required: %v", required)
	}

	body := doc["paths"].(map[string]any)["/default-validation"].(map[string]any)["post"].(map[string]any)["requestBody"].(map[string]any)
	if body["required"] != true {
		t.Errorf("requestBody.required = %v, want true", body["required"])
	}

	if rec := serveRequest(t, r, http.MethodPost, "/default-validation", `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("省略无法满足 nonzero 的字段应 400: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveRequest(t, r, http.MethodPost, "/default-validation", `{"zeroNN":1,"emptyNN":"x","badNN":1}`); rec.Code != http.StatusOK {
		t.Fatalf("显式满足 nonzero 应 200: %d %s", rec.Code, rec.Body.String())
	}
}

// TestGenerateOpenAPI_PathParamDefaultSuppression 锁死必选 path 参数不展示永远无效的
// default；通配尾段零段命中时 default 生效，schema 保留。
func TestGenerateOpenAPI_PathParamDefaultSuppression(t *testing.T) {
	type oaPathDefaultReq struct {
		ID int `json:"id" default:"99"`
	}
	type oaPathDefaultRes struct {
		ID int `json:"id"`
	}
	type oaCatchDefaultReq struct {
		Rest string `json:"rest" default:"fallback"`
	}
	type oaCatchDefaultRes struct {
		Rest string `json:"rest"`
	}
	r := NewRouter()
	r.GET("/pd/{id}", func(_ context.Context, req oaPathDefaultReq) (oaPathDefaultRes, error) {
		return oaPathDefaultRes(req), nil
	})
	r.GET("/pd-catch/{rest...}", func(_ context.Context, req oaCatchDefaultReq) (oaCatchDefaultRes, error) {
		return oaCatchDefaultRes(req), nil
	})
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "PD", Version: "1"})
	paths := doc["paths"].(map[string]any)
	pathSchema := func(path string) map[string]any {
		op := paths[path].(map[string]any)["get"].(map[string]any)
		return op["parameters"].([]any)[0].(map[string]any)["schema"].(map[string]any)
	}
	if got := pathSchema("/pd/{id}"); got["default"] != nil {
		t.Errorf("必选 path 参数不应展示 default: %v", got)
	}
	if got := pathSchema("/pd-catch/{rest}"); got["default"] != "fallback" {
		t.Errorf("通配尾段零段命中保留 default，应展示: %v", got)
	}

	if rec := serveRequest(t, r, http.MethodGet, "/pd/7", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":7`) {
		t.Fatalf("必选 path 应使用路径值: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveRequest(t, r, http.MethodGet, "/pd-catch", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"rest":"fallback"`) {
		t.Fatalf("通配尾段零段命中应保留 default: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveRequest(t, r, http.MethodGet, "/pd-catch/x", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"rest":"x"`) {
		t.Fatalf("通配尾段捕获值应覆盖 default: %d %s", rec.Code, rec.Body.String())
	}
}

// TestGenerateOpenAPI_DashCommaRequired 锁死 json:"-," 与 form:"-" json:"x" 的字段
// 仍参与 JSON required 推断；精确 json:"-" 的字段整体排除，不产生属性也不产生 required。
func TestGenerateOpenAPI_DashCommaRequired(t *testing.T) {
	type oaDashSchemaReq struct {
		Dash     string `json:"-," nonzero:"true"`
		FormDash string `form:"-" json:"v" nonzero:"true"`
		Hidden   string `json:"-" nonzero:"true"`
	}
	type oaDashSchemaRes struct{}
	r := NewRouter()
	r.POST("/dash-schema", func(_ context.Context, _ oaDashSchemaReq) (oaDashSchemaRes, error) {
		return oaDashSchemaRes{}, nil
	})
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Dash", Version: "1"})
	obj := doc["components"].(map[string]any)["schemas"].(map[string]any)["oaDashSchemaReq"].(map[string]any)
	props := obj["properties"].(map[string]any)
	if got := oaSortedKeys(props); !reflect.DeepEqual(got, []string{"-", "v"}) {
		t.Fatalf("JSON 属性 = %v, want [- v]", got)
	}
	required := map[string]bool{}
	for _, name := range obj["required"].([]any) {
		required[name.(string)] = true
	}
	if !required["-"] || !required["v"] || required["Hidden"] {
		t.Fatalf("required = %v, want [- v]", required)
	}
}

// ======== 外部规范校验（kin-openapi） ========

type oaExternalAddr struct {
	City string `json:"city" example:"Hangzhou"`
}

type oaExternalReq struct {
	OpenAPIMeta `tags:"External" summary:"外部校验" description:"参数路由与 query"`
	ID          int       `json:"id" example:"1"`
	Q           string    `json:"q" default:"all"`
	At          time.Time `json:"at" time_format:"unix"`
}

type oaExternalRestReq struct {
	OpenAPIMeta `tags:"External" summary:"剩余路径"`
	Rest        string `json:"rest"`
}

type oaExternalCreateReq struct {
	OpenAPIMeta `tags:"External" summary:"创建"`
	Name        string            `json:"name" nonzero:"true"`
	Addr        oaExternalAddr    `json:"addr"`
	Ref         *oaExternalAddr   `json:"ref"`
	Tags        []string          `json:"tags"`
	Meta        map[string]string `json:"meta"`
}

type oaExternalFileReq struct {
	OpenAPIMeta `tags:"External" summary:"上传"`
	Title       string                `json:"title"`
	File        *multipart.FileHeader `json:"file"`
}

type oaExternalRes struct {
	ID        int               `json:"id"`
	Name      string            `json:"name"`
	CreatedAt time.Time         `json:"created_at"`
	Addr      *oaExternalAddr   `json:"addr"`
	Items     []oaExternalAddr  `json:"items"`
	Meta      map[string]string `json:"meta"`
}

type oaExternalWrapper struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data"`
}

func oaExternalFixtureRes() oaExternalRes {
	return oaExternalRes{
		ID:        42,
		Name:      "alice",
		CreatedAt: time.Unix(1700000000, 0).UTC(),
		Addr:      &oaExternalAddr{City: "Hangzhou"},
		Items:     []oaExternalAddr{{City: "Shanghai"}},
		Meta:      map[string]string{"k": "v"},
	}
}

func buildExternalValidatorRouter() *Router {
	handler := func(_ context.Context, _ oaExternalReq) (oaExternalRes, error) {
		return oaExternalFixtureRes(), nil
	}
	r := NewRouter()
	r.GET("/ext/{id}", func(_ context.Context, req oaExternalReq) (oaExternalRes, error) {
		res := oaExternalFixtureRes()
		res.ID = req.ID
		return res, nil
	})
	r.GET("/ext/files/{rest...}", func(_ context.Context, _ oaExternalRestReq) (oaExternalRes, error) {
		return oaExternalFixtureRes(), nil
	})
	r.GET("/ext/nil-collections", func(_ context.Context, _ oaExternalRestReq) (oaExternalRes, error) {
		return oaExternalRes{ID: 1, Name: "nil", CreatedAt: time.Unix(1700000000, 0).UTC()}, nil
	})
	r.GET("/{rest...}", func(_ context.Context, _ oaExternalRestReq) (oaExternalRes, error) {
		return oaExternalFixtureRes(), nil
	})
	r.POST("/ext", func(_ context.Context, _ oaExternalCreateReq) (oaExternalRes, error) {
		return oaExternalFixtureRes(), nil
	})
	r.POST("/ext/upload", func(_ context.Context, _ oaExternalFileReq) (oaExternalRes, error) {
		return oaExternalFixtureRes(), nil
	})
	r.DELETE("/ext/{id}", handler)
	return r
}

// loadGeneratedOpenAPI 序列化生成文档并用 kin-openapi 加载、执行完整规范校验。
func loadGeneratedOpenAPI(t *testing.T, doc map[string]any) *openapi3.T {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal generated document: %v", err)
	}
	parsed, err := openapi3.NewLoader().LoadFromData(raw)
	if err != nil {
		t.Fatalf("kin-openapi load: %v", err)
	}
	if err := parsed.Validate(context.Background()); err != nil {
		t.Fatalf("kin-openapi validate: %v", err)
	}
	return parsed
}

// TestGenerateOpenAPI_ExternalValidator 用 kin-openapi 作为外部规范 oracle：
// 将 GenerateOpenAPI 产物序列化后加载并执行完整规范校验，覆盖默认/自定义响应包装、
// 必选 path 参数、通配尾段、query、JSON/multipart 请求体、嵌套/指针/map/时间/文件 schema。
// 该测试只校验文档本身符合 OpenAPI 3.0；运行时流量一致性见 TestOpenAPI_ContractTrafficConformance。
func TestGenerateOpenAPI_ExternalValidator(t *testing.T) {
	cases := []struct {
		name    string
		wrapper any
	}{
		{name: "default_wrapper", wrapper: nil},
		{name: "custom_wrapper", wrapper: oaExternalWrapper{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := buildExternalValidatorRouter()
			parsed := loadGeneratedOpenAPI(t, GenerateOpenAPI(router, OpenAPIInfo{
				Title:           "External Validator",
				Description:     "kin-openapi conformance",
				Version:         "1.0.0",
				ResponseWrapper: tc.wrapper,
			}))
			if parsed.OpenAPI != "3.0.3" {
				t.Fatalf("openapi version = %q, want 3.0.3", parsed.OpenAPI)
			}
		})
	}
}

type oaContractExchange struct {
	name        string
	method      string
	target      string
	contentType string
	body        []byte
}

// TestOpenAPI_ContractTrafficConformance 用生成的 OpenAPI 文档校验真实请求与响应流量：
// 请求经 HttpEngine 执行后，分别用 openapi3filter 校验请求参数/请求体与响应状态/响应体，
// 覆盖 path/query、JSON、multipart 文件、通配尾段与默认响应包装。
func TestOpenAPI_ContractTrafficConformance(t *testing.T) {
	router := buildExternalValidatorRouter()
	doc := loadGeneratedOpenAPI(t, GenerateOpenAPI(router, OpenAPIInfo{
		Title:   "Contract Traffic",
		Version: "1.0.0",
	}))
	specRouter, err := legacy.NewRouter(doc)
	if err != nil {
		t.Fatalf("create OpenAPI router: %v", err)
	}

	var multipartBody bytes.Buffer
	writer := multipart.NewWriter(&multipartBody)
	if err := writer.WriteField("title", "contract"); err != nil {
		t.Fatalf("write multipart field: %v", err)
	}
	part, err := writer.CreateFormFile("file", "contract.txt")
	if err != nil {
		t.Fatalf("create multipart file: %v", err)
	}
	if _, err := part.Write([]byte("hello")); err != nil {
		t.Fatalf("write multipart file: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	engine := NewEngine()
	engine.Router = router
	cases := []oaContractExchange{
		{name: "get_path_query", method: http.MethodGet, target: "/ext/42?q=all&at=1700000000"},
		{name: "get_catchall_single_segment", method: http.MethodGet, target: "/ext/files/a.txt"},
		{name: "get_nil_collections", method: http.MethodGet, target: "/ext/nil-collections"},
		{name: "get_root_catchall", method: http.MethodGet, target: "/elsewhere"},
		{
			name:        "post_json",
			method:      http.MethodPost,
			target:      "/ext",
			contentType: "application/json",
			body:        []byte(`{"name":"alice","addr":{"city":"Hangzhou"},"ref":{"city":"Shanghai"},"tags":["a"],"meta":{"k":"v"}}`),
		},
		{
			name:        "post_json_minimal",
			method:      http.MethodPost,
			target:      "/ext",
			contentType: "application/json",
			body:        []byte(`{"name":"alice"}`),
		},
		{
			name:        "post_multipart_file",
			method:      http.MethodPost,
			target:      "/ext/upload",
			contentType: writer.FormDataContentType(),
			body:        multipartBody.Bytes(),
		},
		{name: "delete", method: http.MethodDelete, target: "/ext/42"},
	}

	options := &openapi3filter.Options{IncludeResponseStatus: true, MultiError: true}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newRequest := func() *http.Request {
				req := httptest.NewRequest(tc.method, tc.target, bytes.NewReader(tc.body))
				if tc.contentType != "" {
					req.Header.Set("Content-Type", tc.contentType)
				}
				return req
			}

			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, newRequest())
			if rec.Code != http.StatusOK {
				t.Fatalf("runtime status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}

			request := newRequest()
			route, pathParams, err := specRouter.FindRoute(request)
			if err != nil {
				t.Fatalf("spec route not found: %v", err)
			}
			requestInput := &openapi3filter.RequestValidationInput{
				Request:    request,
				PathParams: pathParams,
				Route:      route,
				Options:    options,
			}
			if err := openapi3filter.ValidateRequest(context.Background(), requestInput); err != nil {
				t.Fatalf("request violates generated contract: %v", err)
			}
			responseInput := (&openapi3filter.ResponseValidationInput{
				RequestValidationInput: requestInput,
				Status:                 rec.Code,
				Header:                 rec.Header(),
				Options:                options,
			}).SetBodyBytes(rec.Body.Bytes())
			if err := openapi3filter.ValidateResponse(context.Background(), responseInput); err != nil {
				t.Fatalf("response violates generated contract: %v", err)
			}
		})
	}
}

// TestOpenAPI_ContractValidatorRejectsMismatch 验证契约校验器本身可失败：
// 缺少 nonzero 必填字段的请求、与响应 schema 类型不符的响应都必须被拒绝，
// 避免正向流量用例在同源谬误下全部绿灯。
func TestOpenAPI_ContractValidatorRejectsMismatch(t *testing.T) {
	router := buildExternalValidatorRouter()
	doc := loadGeneratedOpenAPI(t, GenerateOpenAPI(router, OpenAPIInfo{
		Title:   "Contract Negative",
		Version: "1.0.0",
	}))
	specRouter, err := legacy.NewRouter(doc)
	if err != nil {
		t.Fatalf("create OpenAPI router: %v", err)
	}
	options := &openapi3filter.Options{IncludeResponseStatus: true, MultiError: true}

	t.Run("request_missing_required_field", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/ext", strings.NewReader(`{}`))
		request.Header.Set("Content-Type", "application/json")
		route, pathParams, err := specRouter.FindRoute(request)
		if err != nil {
			t.Fatalf("spec route not found: %v", err)
		}
		err = openapi3filter.ValidateRequest(context.Background(), &openapi3filter.RequestValidationInput{
			Request:    request,
			PathParams: pathParams,
			Route:      route,
			Options:    options,
		})
		if err == nil {
			t.Fatal("expected missing required field to be rejected")
		}
	})

	t.Run("response_type_mismatch", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/ext/42?q=all&at=1700000000", nil)
		route, pathParams, err := specRouter.FindRoute(request)
		if err != nil {
			t.Fatalf("spec route not found: %v", err)
		}
		requestInput := &openapi3filter.RequestValidationInput{
			Request:    request,
			PathParams: pathParams,
			Route:      route,
			Options:    options,
		}
		responseInput := (&openapi3filter.ResponseValidationInput{
			RequestValidationInput: requestInput,
			Status:                 http.StatusOK,
			Header:                 http.Header{"Content-Type": []string{"application/json"}},
			Options:                options,
		}).SetBodyBytes([]byte(`{"data":{"id":"not-an-integer"},"code":0,"message":"success"}`))
		if err := openapi3filter.ValidateResponse(context.Background(), responseInput); err == nil {
			t.Fatal("expected response type mismatch to be rejected")
		}
	})
}

// ======== DOC-23：响应侧 nullable（nil []byte 与顶层 nil *Res） ========

type oaNullableReq struct{}

type oaNullableBytesRes struct {
	Blob []byte `json:"blob"`
}

type oaNullablePtrRes struct {
	ID int `json:"id"`
}

// assertSchemaRef 断言节点引用 wantRef：无字段级装饰时是裸 $ref，有装饰时由单元素 allOf 承载。
// 两种形态都不得出现 $ref 兄弟键（OpenAPI 3.0 会以 extra sibling fields 拒绝整份文档）。
func assertSchemaRef(t *testing.T, node map[string]any, wantRef string, label string) {
	t.Helper()
	if ref, ok := node["$ref"]; ok {
		if ref != wantRef {
			t.Fatalf("%s.$ref = %v, want %s", label, ref, wantRef)
		}
		for _, k := range fieldDecorationKeys {
			if _, has := node[k]; has {
				t.Fatalf("%s 的 $ref 带兄弟键 %q（OpenAPI 3.0 非法）: %v", label, k, node)
			}
		}
		return
	}
	allOf, ok := node["allOf"].([]any)
	if !ok || len(allOf) != 1 {
		t.Fatalf("%s 应为裸 $ref 或单元素 allOf，实际: %v", label, node)
	}
	inner, ok := allOf[0].(map[string]any)
	if !ok || len(inner) != 1 || inner["$ref"] != wantRef {
		t.Fatalf("%s.allOf[0] 应是裸 $ref %s，实际: %v", label, wantRef, allOf[0])
	}
}

// oaMapAt 沿键路径下钻生成的 OpenAPI map，任一层缺失或类型不符即前置失败。
func oaMapAt(t *testing.T, node any, keys ...string) map[string]any {
	t.Helper()
	cur := node
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("节点 %v 不是对象，无法取键 %q（路径 %v）", cur, k, keys)
		}
		cur, ok = m[k]
		if !ok {
			t.Fatalf("缺少键 %q（路径 %v）", k, keys)
		}
	}
	m, ok := cur.(map[string]any)
	if !ok {
		t.Fatalf("节点 %v 不是对象（路径 %v）", cur, keys)
	}
	return m
}

// oaResponseWrapName 取某 GET 路由 200 响应引用的包装 schema 名。
func oaResponseWrapName(t *testing.T, doc map[string]any, path string) string {
	t.Helper()
	schema := oaMapAt(t, doc, "paths", path, "get", "responses", "200", "content", "application/json", "schema")
	ref, ok := schema["$ref"].(string)
	if !ok {
		t.Fatalf("%s 的响应 schema 不是 $ref: %v", path, schema)
	}
	return strings.TrimPrefix(ref, "#/components/schemas/")
}

// TestOpenAPI_NullableResponseTraffic 锁死响应侧的两处可空形态（DOC-23）：
// nil []byte 经 encoding/json 序列化为 null（不是 ""），顶层 *Res 为 nil 时 data 为 null。
// 二者都必须在 schema 上标 nullable，且顶层指针的 nullable 只能挂在 allOf 外层
// （$ref 兄弟键会让整份文档校验失败）。同一 Res 类型同时以值/指针形式返回时，
// 两份包装 schema 不能互相覆盖。
// oracle：kin-openapi 先做整份文档规范校验，再逐条校验真实响应流量。
func TestOpenAPI_NullableResponseTraffic(t *testing.T) {
	router := NewRouter()
	router.GET("/nil-bytes", func(_ context.Context, _ oaNullableReq) (oaNullableBytesRes, error) {
		return oaNullableBytesRes{}, nil
	})
	router.GET("/some-bytes", func(_ context.Context, _ oaNullableReq) (oaNullableBytesRes, error) {
		return oaNullableBytesRes{Blob: []byte("hi")}, nil
	})
	router.GET("/nil-ptr", func(_ context.Context, _ oaNullableReq) (*oaNullablePtrRes, error) {
		return nil, nil
	})
	router.GET("/some-ptr", func(_ context.Context, _ oaNullableReq) (*oaNullablePtrRes, error) {
		return &oaNullablePtrRes{ID: 7}, nil
	})
	router.GET("/value-ptr", func(_ context.Context, _ oaNullableReq) (oaNullablePtrRes, error) {
		return oaNullablePtrRes{ID: 9}, nil
	})

	doc := GenerateOpenAPI(router, OpenAPIInfo{Title: "Nullable Response", Version: "1.0.0"})
	loadGeneratedOpenAPI(t, doc)

	// nil []byte 的响应 schema：string/byte 且 nullable
	bytesWrap := oaResponseWrapName(t, doc, "/nil-bytes")
	blob := oaMapAt(t, doc, "components", "schemas", bytesWrap, "properties", "data")
	blobRef, ok := blob["$ref"].(string)
	if !ok {
		t.Fatalf("值类型 Res 的 data 应是裸 $ref，实际 %v", blob)
	}
	blobSchema := oaMapAt(t, doc, "components", "schemas", strings.TrimPrefix(blobRef, "#/components/schemas/"), "properties", "blob")
	if blobSchema["type"] != "string" || blobSchema["format"] != "byte" || blobSchema["nullable"] != true {
		t.Fatalf("响应 []byte 应为 nullable 的 string/byte，实际 %v", blobSchema)
	}

	// 顶层 *Res：data 为 allOf + nullable，且 allOf[0] 是裸 $ref（无兄弟键）
	ptrWrap := oaResponseWrapName(t, doc, "/nil-ptr")
	ptrData := oaMapAt(t, doc, "components", "schemas", ptrWrap, "properties", "data")
	if ptrData["nullable"] != true {
		t.Fatalf("顶层指针 Res 的 data 应 nullable，实际 %v", ptrData)
	}
	if _, hasRef := ptrData["$ref"]; hasRef {
		t.Fatalf("nullable 不得作为 $ref 兄弟键，实际 %v", ptrData)
	}
	allOf, ok := ptrData["allOf"].([]any)
	if !ok || len(allOf) != 1 {
		t.Fatalf("data 应为单元素 allOf，实际 %v", ptrData["allOf"])
	}
	inner, ok := allOf[0].(map[string]any)
	if !ok || len(inner) != 1 || inner["$ref"] == nil {
		t.Fatalf("allOf[0] 应是裸 $ref，实际 %v", allOf[0])
	}

	// 值形式返回同一类型：data 仍是裸 $ref、不可空，且包装 schema 与指针形式不共用
	valueWrap := oaResponseWrapName(t, doc, "/value-ptr")
	if valueWrap == ptrWrap {
		t.Fatalf("值/指针 Res 共用同一包装 schema %q，可空性会互相覆盖", valueWrap)
	}
	valueData := oaMapAt(t, doc, "components", "schemas", valueWrap, "properties", "data")
	if _, hasNullable := valueData["nullable"]; hasNullable {
		t.Fatalf("值类型 Res 的 data 不应 nullable，实际 %v", valueData)
	}
	if valueData["$ref"] != inner["$ref"] {
		t.Fatalf("值/指针形式应引用同一份数据 schema: %v vs %v", valueData["$ref"], inner["$ref"])
	}

	// 真实流量：五条路由的响应都必须通过生成契约的校验
	parsed := loadGeneratedOpenAPI(t, doc)
	specRouter, err := legacy.NewRouter(parsed)
	if err != nil {
		t.Fatalf("create OpenAPI router: %v", err)
	}
	engine := NewEngine()
	engine.Router = router
	options := &openapi3filter.Options{IncludeResponseStatus: true, MultiError: true}
	for _, path := range []string{"/nil-bytes", "/some-bytes", "/nil-ptr", "/some-ptr", "/value-ptr"} {
		t.Run(strings.TrimPrefix(path, "/"), func(t *testing.T) {
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("runtime status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			request := httptest.NewRequest(http.MethodGet, path, nil)
			route, pathParams, err := specRouter.FindRoute(request)
			if err != nil {
				t.Fatalf("spec route not found: %v", err)
			}
			requestInput := &openapi3filter.RequestValidationInput{
				Request:    request,
				PathParams: pathParams,
				Route:      route,
				Options:    options,
			}
			responseInput := (&openapi3filter.ResponseValidationInput{
				RequestValidationInput: requestInput,
				Status:                 rec.Code,
				Header:                 rec.Header(),
				Options:                options,
			}).SetBodyBytes(rec.Body.Bytes())
			if err := openapi3filter.ValidateResponse(context.Background(), responseInput); err != nil {
				t.Fatalf("响应违反生成契约: %v; body=%s", err, rec.Body.String())
			}
		})
	}

	// 反向自检：值类型 Res 的 data 不可空，null 必须被拒绝（证明上面的正向绿灯不是空转）
	request := httptest.NewRequest(http.MethodGet, "/value-ptr", nil)
	route, pathParams, err := specRouter.FindRoute(request)
	if err != nil {
		t.Fatalf("spec route not found: %v", err)
	}
	requestInput := &openapi3filter.RequestValidationInput{
		Request:    request,
		PathParams: pathParams,
		Route:      route,
		Options:    options,
	}
	responseInput := (&openapi3filter.ResponseValidationInput{
		RequestValidationInput: requestInput,
		Status:                 http.StatusOK,
		Header:                 http.Header{"Content-Type": []string{"application/json"}},
		Options:                options,
	}).SetBodyBytes([]byte(`{"data":null,"code":0,"message":"success"}`))
	if err := openapi3filter.ValidateResponse(context.Background(), responseInput); err == nil {
		t.Fatal("值类型 Res 的 data 为 null 时应被拒绝，校验器可能空转")
	}
}

// oaTypedNoopHandler 用 reflect 构造 func(context.Context, reqType) (struct{}, error) 形态的
// 空 handler，便于按表驱动注册不同 Req 类型（注册入口按反射校验签名，不要求编译期具体类型）。
func oaTypedNoopHandler(reqType reflect.Type) any {
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	errType := reflect.TypeOf((*error)(nil)).Elem()
	fnType := reflect.FuncOf([]reflect.Type{ctxType, reqType},
		[]reflect.Type{reflect.TypeOf(struct{}{}), errType}, false)
	return reflect.MakeFunc(fnType, func(_ []reflect.Value) []reflect.Value {
		return []reflect.Value{reflect.ValueOf(struct{}{}), reflect.Zero(errType)}
	}).Interface()
}

// TestOpenAPI_NestedStructDecorationsValid 锁死 DOC-25 的完整矩阵：值嵌套 / 指针嵌套 /
// 双层指针嵌套 struct 分别带 description、example、deprecated 的单独与组合形态，
// 装饰一律挂在 allOf 外层、内层保持裸 $ref，整份文档必须通过 kin-openapi 规范校验。
// 指针形态额外带 nullable；值形态不得 nullable。
func TestOpenAPI_NestedStructDecorationsValid(t *testing.T) {
	type oaDecSub struct {
		V string `json:"v"`
	}
	type oaDecDescriptionReq struct {
		Sub oaDecSub `json:"sub" description:"描述"`
	}
	type oaDecExampleReq struct {
		Sub oaDecSub `json:"sub" example:"{\"v\":\"x\"}"`
	}
	type oaDecExampleNotObjectReq struct {
		Sub oaDecSub `json:"sub" example:"示例"`
	}
	type oaDecDeprecatedReq struct {
		Sub oaDecSub `json:"sub" deprecated:"true"`
	}
	type oaDecAllReq struct {
		Sub oaDecSub `json:"sub" description:"描述" example:"{\"v\":\"x\"}" deprecated:"true"`
	}
	type oaDecPtrAllReq struct {
		Sub *oaDecSub `json:"sub" description:"描述" example:"{\"v\":\"x\"}" deprecated:"true"`
	}
	type oaDecPtrPtrAllReq struct {
		Sub **oaDecSub `json:"sub" description:"描述" example:"{\"v\":\"x\"}" deprecated:"true"`
	}
	type oaDecPlainReq struct {
		Sub oaDecSub `json:"sub"`
	}

	cases := []struct {
		name         string
		req          any
		wantNullable bool
		wantKeys     []string
	}{
		{"value_description", oaDecDescriptionReq{}, false, []string{"description"}},
		{"value_example", oaDecExampleReq{}, false, []string{"example"}},
		{"value_deprecated", oaDecDeprecatedReq{}, false, []string{"deprecated"}},
		{"value_all", oaDecAllReq{}, false, []string{"description", "example", "deprecated"}},
		{"ptr_all", oaDecPtrAllReq{}, true, []string{"description", "example", "deprecated"}},
		{"ptrptr_all", oaDecPtrPtrAllReq{}, true, []string{"description", "example", "deprecated"}},
		{"value_plain", oaDecPlainReq{}, false, nil},
		// 对象 schema 的 example 必须是 JSON 对象；非对象示例被跳过（否则整份文档校验失败）
		{"value_example_not_object", oaDecExampleNotObjectReq{}, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRouter()
			r.POST("/dec", oaTypedNoopHandler(reflect.TypeOf(tc.req)))
			doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "Nested Decorations", Version: "1.0.0"})
			loadGeneratedOpenAPI(t, doc)

			reqName := reflect.TypeOf(tc.req).Name()
			sub := oaMapAt(t, doc, "components", "schemas", reqName, "properties", "sub")
			if tc.wantNullable {
				if sub["nullable"] != true {
					t.Fatalf("指针嵌套应 nullable，实际 %v", sub)
				}
			} else if _, has := sub["nullable"]; has {
				t.Fatalf("值嵌套不应 nullable，实际 %v", sub)
			}
			for _, k := range tc.wantKeys {
				if _, has := sub[k]; !has {
					t.Fatalf("装饰 %q 应挂在最外层，实际 %v", k, sub)
				}
			}
			if ex, has := sub["example"]; has {
				obj, ok := ex.(map[string]any)
				if !ok || obj["v"] != "x" {
					t.Fatalf("对象 schema 的 example 应是 JSON 对象，实际 %#v", ex)
				}
			}
			if len(tc.wantKeys) == 0 {
				if _, isRef := sub["$ref"]; !isRef {
					t.Fatalf("无装饰的值嵌套应是裸 $ref，实际 %v", sub)
				}
				return
			}
			if _, isRef := sub["$ref"]; isRef {
				t.Fatalf("带装饰时顶层不得出现 $ref，实际 %v", sub)
			}
			allOf, ok := sub["allOf"].([]any)
			if !ok || len(allOf) != 1 {
				t.Fatalf("应为单元素 allOf（不许多层嵌套），实际 %v", sub["allOf"])
			}
			inner, ok := allOf[0].(map[string]any)
			if !ok || len(inner) != 1 || inner["$ref"] == nil {
				t.Fatalf("allOf[0] 应是裸 $ref（内层副本已摘除），实际 %v", allOf[0])
			}
		})
	}
}

// oaRequestBodyProps 取某路由请求体在指定 Content-Type 下的 schema 属性集合。
func oaRequestBodyProps(t *testing.T, doc map[string]any, path, method, contentType string) map[string]any {
	t.Helper()
	schema := oaMapAt(t, doc, "paths", path, method, "requestBody", "content", contentType, "schema")
	ref, ok := schema["$ref"].(string)
	if !ok {
		t.Fatalf("%s %s 的请求体 schema 不是 $ref: %v", method, path, schema)
	}
	name := strings.TrimPrefix(ref, "#/components/schemas/")
	return oaMapAt(t, doc, "components", "schemas", name, "properties")
}

// TestOpenAPI_FileFieldNotInJSONSchema 锁死 DOC-26 的文档侧：文件只能来自 multipart，
// 请求侧 JSON schema 不得展示文件字段（含 form:"-"、文件切片与嵌套结构里的文件字段），
// 否则调用方会以为能用 JSON 传文件而运行期被清零。multipart 请求体仍按 binary 描述；
// 响应角色照实描述 encoding/json 的序列化产物，不做跳过。
func TestOpenAPI_FileFieldNotInJSONSchema(t *testing.T) {
	type oaFileJSONReq struct {
		Name string                `json:"name"`
		File *multipart.FileHeader `form:"-" json:"file"`
	}
	type oaFileSliceJSONReq struct {
		Name  string                  `json:"name"`
		Files []*multipart.FileHeader `form:"-" json:"files"`
	}
	type oaFileNestedInner struct {
		Note string                `json:"note"`
		File *multipart.FileHeader `json:"file"`
	}
	type oaFileNestedReq struct {
		Inner oaFileNestedInner `json:"inner"`
	}
	type oaFileMultipartReq struct {
		Name string                `form:"name"`
		File *multipart.FileHeader `form:"file"`
	}
	type oaFileRes struct {
		File *multipart.FileHeader `json:"file"`
	}
	type oaFileNoop struct{}

	r := NewRouter()
	r.POST("/file-json", func(_ context.Context, req oaFileJSONReq) (oaFileNoop, error) { return oaFileNoop{}, nil })
	r.POST("/file-slice-json", func(_ context.Context, req oaFileSliceJSONReq) (oaFileNoop, error) { return oaFileNoop{}, nil })
	r.POST("/file-nested-json", func(_ context.Context, req oaFileNestedReq) (oaFileNoop, error) { return oaFileNoop{}, nil })
	r.POST("/file-multipart", func(_ context.Context, req oaFileMultipartReq) (oaFileNoop, error) { return oaFileNoop{}, nil })
	r.POST("/file-res", func(_ context.Context, _ oaFileNoop) (oaFileRes, error) { return oaFileRes{}, nil })
	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	loadGeneratedOpenAPI(t, doc)

	for _, tc := range []struct {
		path    string
		absent  string
		present string
	}{
		{"/file-json", "file", "name"},
		{"/file-slice-json", "files", "name"},
	} {
		t.Run(strings.TrimPrefix(tc.path, "/"), func(t *testing.T) {
			props := oaRequestBodyProps(t, doc, tc.path, "post", "application/json")
			if _, ok := props[tc.absent]; ok {
				t.Fatalf("JSON 请求体不得展示文件字段 %q，实际 %v", tc.absent, props)
			}
			if _, ok := props[tc.present]; !ok {
				t.Fatalf("普通字段 %q 应保留，实际 %v", tc.present, props)
			}
		})
	}

	t.Run("nested", func(t *testing.T) {
		props := oaRequestBodyProps(t, doc, "/file-nested-json", "post", "application/json")
		inner, ok := props["inner"].(map[string]any)
		if !ok {
			t.Fatalf("inner 应为对象 schema，实际 %v", props["inner"])
		}
		ref, _ := inner["$ref"].(string)
		name := strings.TrimPrefix(ref, "#/components/schemas/")
		innerProps := oaMapAt(t, doc, "components", "schemas", name, "properties")
		if _, ok := innerProps["file"]; ok {
			t.Fatalf("嵌套结构的 JSON schema 也不得展示文件字段，实际 %v", innerProps)
		}
		if _, ok := innerProps["note"]; !ok {
			t.Fatalf("嵌套结构的普通字段应保留，实际 %v", innerProps)
		}
	})

	t.Run("multipart_still_binary", func(t *testing.T) {
		props := oaRequestBodyProps(t, doc, "/file-multipart", "post", "multipart/form-data")
		file := oaMapAt(t, props, "file")
		if file["type"] != "string" || file["format"] != "binary" {
			t.Fatalf("multipart 文件字段应为 string/binary，实际 %v", file)
		}
	})

	t.Run("response_role_keeps_field", func(t *testing.T) {
		wrap := oaMapAt(t, doc, "paths", "/file-res", "post", "responses", "200", "content", "application/json", "schema")
		wrapName := strings.TrimPrefix(wrap["$ref"].(string), "#/components/schemas/")
		data := oaMapAt(t, doc, "components", "schemas", wrapName, "properties", "data")
		ref, _ := data["$ref"].(string)
		resName := strings.TrimPrefix(ref, "#/components/schemas/")
		props := oaMapAt(t, doc, "components", "schemas", resName, "properties")
		if _, ok := props["file"]; !ok {
			t.Fatalf("响应角色照实描述序列化产物，文件字段应保留，实际 %v", props)
		}
	})
}

// oaOrderSameReq 既作 multipart 顶层请求体（含文件字段），又作 JSON 请求体的嵌套结构，
// 用于验证同类型同角色、form 维度不同时的 schema 序号分配顺序。
type oaOrderSameReq struct {
	Name string                `form:"name" json:"name"`
	File *multipart.FileHeader `form:"file" json:"file"`
}

type oaOrderWrapperReq struct {
	Inner oaOrderSameReq `json:"inner"`
}

// TestOpenAPI_SchemaNumberingFollowsSortedTraversal 锁死 DOC-32：schema 裸名与序号按
// 排序后的 method 升序、同 method 再 path 升序的遍历顺序分配，与路由注册顺序无关。
// 覆盖同 method 路径逆序注册、不同 method（method 优先于 path）、同路径不同 method，
// 并验证重复生成字节一致。
func TestOpenAPI_SchemaNumberingFollowsSortedTraversal(t *testing.T) {
	uploadHandler := func(_ context.Context, req oaOrderSameReq) (struct{}, error) { return struct{}{}, nil }
	jsonHandler := func(_ context.Context, req oaOrderWrapperReq) (struct{}, error) { return struct{}{}, nil }

	// refName 取某路由请求体（或其嵌套 inner）引用的 schema 名。
	refName := func(t *testing.T, doc map[string]any, path, method string, nested bool) string {
		t.Helper()
		ct := "application/json"
		if !nested {
			ct = "multipart/form-data"
		}
		schema := oaMapAt(t, doc, "paths", path, strings.ToLower(method), "requestBody", "content", ct, "schema")
		if nested {
			outer := strings.TrimPrefix(schema["$ref"].(string), "#/components/schemas/")
			schema = oaMapAt(t, doc, "components", "schemas", outer, "properties", "inner")
		}
		ref, ok := schema["$ref"].(string)
		if !ok {
			t.Fatalf("%s %s 的 schema 不是 $ref: %v", method, path, schema)
		}
		return strings.TrimPrefix(ref, "#/components/schemas/")
	}

	cases := []struct {
		name       string
		jsonMethod string
		jsonPath   string
		upMethod   string
		upPath     string
		wantBare   string // 拿到裸名的那一侧：upload 或 json
	}{
		// 同 method，路径排序在前的 upload 后注册，仍拿裸名
		{"same_method_reverse_registration", "POST", "/z-json", "POST", "/a-upload", "upload"},
		// method 优先于 path：POST /z-json 先于 PUT /a-upload 遍历
		{"method_major_over_path", "POST", "/z-json", "PUT", "/a-upload", "json"},
		// 同路径不同 method：POST 先于 PUT
		{"same_path_different_method", "PUT", "/x", "POST", "/x", "upload"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := NewRouter()
			// 刻意先注册 JSON 侧，再注册 multipart 侧
			switch c.jsonMethod {
			case "POST":
				r.POST(c.jsonPath, jsonHandler)
			case "PUT":
				r.PUT(c.jsonPath, jsonHandler)
			}
			switch c.upMethod {
			case "POST":
				r.POST(c.upPath, uploadHandler)
			case "PUT":
				r.PUT(c.upPath, uploadHandler)
			}
			doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
			loadGeneratedOpenAPI(t, doc)

			upName := refName(t, doc, c.upPath, c.upMethod, false)
			jsonName := refName(t, doc, c.jsonPath, c.jsonMethod, true)
			wantUp, wantJSON := "oaOrderSameReq", "oaOrderSameReq2"
			if c.wantBare == "json" {
				wantUp, wantJSON = "oaOrderSameReq2", "oaOrderSameReq"
			}
			if upName != wantUp || jsonName != wantJSON {
				t.Fatalf("upload=%s json=%s, want upload=%s json=%s", upName, jsonName, wantUp, wantJSON)
			}

			again := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
			a, err := json.Marshal(doc)
			if err != nil {
				t.Fatalf("marshal first doc: %v", err)
			}
			b, err := json.Marshal(again)
			if err != nil {
				t.Fatalf("marshal second doc: %v", err)
			}
			if !bytes.Equal(a, b) {
				t.Fatal("重复生成的文档应字节一致")
			}
		})
	}
}

// TestOpenAPI_ExampleObjectSchemaRule 锁死 map 形态的 example 规则：对象 schema 的 example
// 必须是 JSON 对象文本，合法时按对象写入，非对象（字符串/数组/非法 JSON）时跳过并告警，
// 整份文档仍通过 kin-openapi 校验（DOC-25 修复的同一约束在 map 分支上的表现）。
func TestOpenAPI_ExampleObjectSchemaRule(t *testing.T) {
	type oaMapExampleReq struct {
		Good map[string]string `json:"good" example:"{\"a\":\"b\"}"`
		Bad  map[string]string `json:"bad" example:"示例"`
		Arr  map[string]string `json:"arr" example:"[1,2]"`
	}
	r := NewRouter()
	r.POST("/map-example", oaTypedNoopHandler(reflect.TypeOf(oaMapExampleReq{})))

	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)

	doc := GenerateOpenAPI(r, OpenAPIInfo{Title: "t", Version: "1"})
	loadGeneratedOpenAPI(t, doc)

	props := oaMapAt(t, doc, "components", "schemas", "oaMapExampleReq", "properties")
	good := oaMapAt(t, props, "good")
	ex, ok := good["example"].(map[string]any)
	if !ok || ex["a"] != "b" {
		t.Fatalf("合法对象 example 应按对象写入，实际 %v", good["example"])
	}
	for _, name := range []string{"bad", "arr"} {
		node := oaMapAt(t, props, name)
		if _, has := node["example"]; has {
			t.Fatalf("%s 的非对象 example 应被跳过，实际 %v", name, node)
		}
	}
	// 声明的是「跳过并告警」：只验证跳过时，告警被静默删除也恒绿
	if n := strings.Count(buf.String(), "example tag is not a JSON object"); n != 2 {
		t.Fatalf("bad/arr 各应告警一次，实际 %d 次，日志: %s", n, buf.String())
	}
}
