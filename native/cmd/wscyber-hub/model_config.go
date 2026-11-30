package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"connectrpc.com/connect"
	"github.com/chainreactors/cyber/agent/provider"
	"github.com/chainreactors/cyber/core/extension"
	"github.com/chainreactors/cyber/core/types"
	cfg "github.com/chainreactors/cyber/pkg/config"
	"github.com/chainreactors/cyber/pkg/rpc"
	webpkg "github.com/chainreactors/cyber/pkg/web"
	webapi "github.com/chainreactors/cyber/pkg/web/api"
	"github.com/chainreactors/cyber/pkg/web/host"
	webservice "github.com/chainreactors/cyber/pkg/web/service"
	"google.golang.org/protobuf/proto"

	businesswebapi "wscyber/native/webapi"
)

// 只限制配置范围和错误输出；文件算法、秘密保留、运行时快照归原生存储。
// 本模式不创建 Provider/Profile/节点，不验证模型端点，也不发送模型请求。
type modelConfigStore struct {
	native *host.FileConfigStore
	// committed（可为 nil）在配置提交成功后调用（审计 model_config.*，TENANCY §8）。
	committed func(ctx context.Context)
}

var _ webservice.ConfigStore = (*modelConfigStore)(nil)

func newModelConfigStore(stateDir string) *modelConfigStore {
	directory := filepath.Join(stateDir, "model-config")
	codec := host.SharedConfigCodec()
	codec.Validate = validateModelConfig
	return &modelConfigStore{native: &host.FileConfigStore{
		Explicit: filepath.Join(directory, "cyber.yaml"),
		Codec:    codec,
		Runtime: &cfg.Option{
			Sections: codec.Sections,
			Context: &cfg.Context{
				Directory: directory, Home: directory,
				Executable: filepath.Join(directory, "wscyber-hub"),
				LookupEnv:  func(string) (string, bool) { return "", false },
			},
		},
	}}
}

func validateModelConfig(value *types.DistributeConfig) error {
	if value == nil {
		return nil
	}
	// 空映射/空消息没有实际设置，兼容原生 ConfigPanel 的提交形状。
	// optional timeout 即使显式为0也有字段存在，属于Agent修改，仍拒绝。
	if proto.Size(value.Agent) != 0 || proto.Size(value.Traffic) != 0 || proto.Size(value.Node) != 0 ||
		len(value.Extensions) != 0 || len(value.ProtoReflect().GetUnknown()) != 0 {
		return webapi.Errorf(webapi.CodeInvalidArgument, "此模式仅支持模型配置，不接受 Agent、流量、节点或扩展设置")
	}
	if err := webapi.ValidateLLMConfig(value.Llm); err != nil {
		// 原生校验可能引用用户填写的名称；不将该错误及配置正文写入诊断。
		return webapi.Errorf(webapi.CodeInvalidArgument, "模型配置无效：请检查供应商、模型、配置标识和数值范围")
	}
	return nil
}

func (s *modelConfigStore) GetDistributeConfig(ctx context.Context) (string, bool, *types.DistributeConfig, error) {
	path, loaded, value, err := s.native.GetDistributeConfig(ctx)
	if err != nil {
		return "", false, nil, modelStoreError(ctx, "无法读取私有模型配置")
	}
	if err := validateModelConfig(value); err != nil {
		return "", false, nil, err
	}
	return path, loaded, value, nil
}

func (s *modelConfigStore) PrepareDistributeConfig(ctx context.Context, value *types.DistributeConfig) (*webservice.PreparedConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateModelConfig(value); err != nil {
		return nil, err
	}
	value = proto.CloneOf(value)
	if value != nil {
		// 不把空消息落成非LLM配置章节；未传入字段由原生存储保持。
		value.Agent, value.Traffic, value.Node, value.Extensions = nil, nil, nil, nil
	}
	prepared, err := s.native.PrepareDistributeConfig(ctx, value)
	if err != nil {
		return nil, modelStoreError(ctx, "无法准备私有模型配置；未提交更改")
	}
	return prepared, nil
}

func (s *modelConfigStore) CommitDistributeConfig(ctx context.Context, prepared *webservice.PreparedConfig) error {
	if err := s.native.CommitDistributeConfig(ctx, prepared); err != nil {
		return modelStoreError(ctx, "无法提交私有模型配置")
	}
	if s.committed != nil {
		s.committed(ctx)
	}
	return nil
}

func (s *modelConfigStore) DiscardDistributeConfig(prepared *webservice.PreparedConfig) {
	s.native.DiscardDistributeConfig(prepared)
}

func modelStoreError(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return webapi.Errorf(webapi.CodeFailedPrecondition, "%s", message)
}

// auditModelConfigCommit 返回提交回调：按 Connect 过程名区分保存/切换当前档，登记平台级审计。
func auditModelConfigCommit(capability interface {
	AuditModelConfig(context.Context, string, string)
}) func(context.Context) {
	return func(ctx context.Context) {
		procedure := ""
		if info, ok := connect.CallInfoForHandlerContext(ctx); ok {
			procedure = info.Spec().Procedure
		}
		action := "model_config.update"
		if procedure == rpc.ConfigServiceActivateProfileProcedure {
			action = "model_config.activate"
		}
		capability.AuditModelConfig(ctx, action, procedure)
	}
}

// 原生Config API的独立probe可自带base_url/proxy并借用已存key，不能仅约束存储。
// 精确方法路由覆盖原生ConfigService前缀；其他Config RPC保持原实现。
func modelProbeDenialExtension() extension.Extension {
	return extension.Func{LoadFunc: func(scope *extension.Scope) error {
		auth, err := extension.Use[webpkg.Auth](scope)
		if err != nil {
			return err
		}
		return extension.Add(scope,
			webpkg.Route{Pattern: rpc.ConfigServiceTestLLMProcedure, Handler: deniedModelProbe[types.LLMProbeRequest, types.LLMProbeResult](rpc.ConfigServiceTestLLMProcedure, auth)},
			webpkg.Route{Pattern: rpc.ConfigServiceListModelsProcedure, Handler: deniedModelProbe[types.LLMProbeRequest, types.ListModelsResult](rpc.ConfigServiceListModelsProcedure, auth)},
			webpkg.Route{Pattern: rpc.ConfigServiceTestConnectionProcedure, Handler: deniedModelProbe[types.TestConnectionRequest, types.TestConnectionResponse](rpc.ConfigServiceTestConnectionProcedure, auth)},
		)
	}}
}

func deniedModelProbe[Request, Response any](procedure string, auth webpkg.Auth) *connect.Handler {
	return connect.NewUnaryHandler(procedure, func(_ context.Context, request *connect.Request[Request]) (*connect.Response[Response], error) {
		// 原生Auth的HTTP Middleware仅保护/api/；RPC必须使用同一Auth做认证。
		// 只借用其Bearer/Cookie策略，不实现另一份令牌/会话校验。
		if auth == nil || !auth.Authenticate(&http.Request{Header: request.Header()}) {
			return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid or missing access key"))
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("仅配置管理模式不提供模型探测、模型列表或连接测试；未发送请求"))
	}, connect.WithReadMaxBytes(64<<10))
}

// researchModelReader 是 --model-config（仅配置管理、无节点）模式的“沿用研究模型”读取：该模式只有一份文件配置，
// 不分用户，忽略所有者。正式/演示模型节点模式按所有者解析（researchModelReaderFor）。
func researchModelReader(store webservice.ConfigStore) businesswebapi.ResearchModelReader {
	return func(ctx context.Context, _ string) (provider.ProviderConfig, error) {
		_, _, value, err := store.GetDistributeConfig(ctx)
		if err != nil {
			return provider.ProviderConfig{}, err
		}
		if value == nil || value.GetLlm() == nil {
			return provider.ProviderConfig{}, nil
		}
		return cloneModelNodeConfig(cfg.ProviderConfigFromProto(value.GetLlm())), nil
	}
}

// legacyModelConfigPath 是 P6c 之前的全局研究模型配置文件（state-dir 下）。
func legacyModelConfigPath(stateDir string) string {
	return filepath.Join(stateDir, "model-config", "cyber.yaml")
}

// importLegacyModelConfig（TENANCY §13.7）：state-dir 下旧 cyber.yaml 存在 → 用原生文件存储解析（含密钥）→ 平台默认档为空时
// 导入为平台默认档（允许开关默认关闭，§16.1）并把全部档复制为最早管理员的个人档（当前档＝yaml 当前档，节点沿用旧 ID）；
// 还没有管理员则推迟到首个管理员出现。之后 yaml 改名 cyber.yaml.imported，不再读（开发期不另做备份）。幂等：
// 平台默认档已存在时只改名。每次启动都补做推迟的个人档复制。
func importLegacyModelConfig(ctx context.Context, stateDir string, capability *businesswebapi.Capability) error {
	path := legacyModelConfigPath(stateDir)
	if _, err := os.Lstat(path); err == nil {
		_, _, value, err := newModelConfigStore(stateDir).native.GetDistributeConfig(ctx)
		if err != nil {
			return fmt.Errorf("读取旧模型配置 %s 失败（未导入、未改名）", path)
		}
		result, err := capability.ImportLegacyModelConfig(ctx, value.GetLlm())
		if err != nil {
			return fmt.Errorf("导入旧模型配置: %w", err)
		}
		if err := os.Rename(path, path+".imported"); err != nil {
			return fmt.Errorf("旧模型配置已导入，但改名失败: %w", err)
		}
		switch {
		case result.Imported && result.Pending:
			notice("已把旧模型配置导入为平台默认档（当前档 %q）；还没有管理员，建首个管理员后其个人档自动补上；原文件改名 cyber.yaml.imported", result.ActiveName)
		case result.Imported:
			notice("已把旧模型配置导入为平台默认档并复制 %d 个档为首个管理员的个人档（当前档 %q）；原文件改名 cyber.yaml.imported", result.Profiles, result.ActiveName)
		default:
			notice("平台默认模型已存在，旧模型配置未再导入；原文件改名 cyber.yaml.imported")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("检查旧模型配置: %w", err)
	}
	if result, err := capability.CompleteModelImport(ctx); err != nil {
		return fmt.Errorf("补复制首个管理员个人档: %w", err)
	} else if result.AdminID != "" {
		notice("已把导入的模型配置复制为首个管理员的个人档（%d 个档）", result.Profiles)
	}
	return nil
}
