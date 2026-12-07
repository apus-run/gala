#!/usr/bin/env bash
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

# 动态读取当前版本号作为示例（优先 version.go，其次最新根标签，最后回退 v0.1.0）
EXAMPLE_VERSION="$(sed -nE 's/^[[:space:]]*Version[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' "$REPO_ROOT/version.go" 2>/dev/null | head -n 1 || true)"
if [ -z "$EXAMPLE_VERSION" ]; then
    EXAMPLE_VERSION="$(git tag -l 'v[0-9]*' --sort=-v:refname 2>/dev/null | head -n 1 || true)"
fi
EXAMPLE_VERSION="${EXAMPLE_VERSION:-v0.1.0}"

VERSION=""
AUTO_CONFIRM=false
DRY_RUN=false
REMOTE="origin"
SELECTED_MODULES=()

usage() {
    cat <<EOF
用法: $0 <版本号> [选项]

选项:
  -m, --module <path>  仅发布指定模块（可重复传入）；支持 "." 表示根模块，
                       支持 Go 风格 "/..." 或 "..." 匹配子树（如 components/db/...）
  -y, --yes            跳过交互确认
  -n, --dry-run        仅预览将要创建与跳过的标签，不写入也不推送
  -r, --remote <name>  指定推送的远端仓库（默认: origin）
  -h, --help           显示此帮助信息

示例:
  # 全仓预演 / 发布
  $0 $EXAMPLE_VERSION --dry-run
  $0 $EXAMPLE_VERSION --yes

  # 单独发布某一个模块 / 多个模块 / 子树 / v2 模块
  $0 $EXAMPLE_VERSION -m components/db --dry-run
  $0 $EXAMPLE_VERSION -m components/db -m pkg/errcode --yes
  $0 $EXAMPLE_VERSION -m components/db/... --dry-run
  $0 v2.0.0 -m components/conf/v2 --dry-run
EOF
}

while [ $# -gt 0 ]; do
    case "$1" in
        -m|--module)
            [ $# -lt 2 ] && echo "❌ --module 需要指定模块路径" >&2 && exit 1
            SELECTED_MODULES+=("$2")
            shift 2
            ;;
        --module=*)
            SELECTED_MODULES+=("${1#--module=}")
            shift
            ;;
        -y|--yes)
            AUTO_CONFIRM=true
            shift
            ;;
        -n|--dry-run)
            DRY_RUN=true
            shift
            ;;
        -r|--remote)
            [ $# -lt 2 ] && echo "❌ --remote 需要指定远端名称" >&2 && exit 1
            REMOTE="$2"
            shift 2
            ;;
        --remote=*)
            REMOTE="${1#--remote=}"
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        -*)
            echo "❌ 未知选项: $1" >&2
            usage >&2
            exit 1
            ;;
        *)
            if [ -n "$VERSION" ]; then
                echo "❌ 多余的参数: $1" >&2
                exit 1
            fi
            VERSION="$1"
            shift
            ;;
    esac
done

if [ -z "$VERSION" ]; then
    echo "❌ 版本号不能为空" >&2
    usage >&2
    exit 1
fi

# 严格 SemVer（禁止前导零，如 v01.0.0）
if [[ ! "$VERSION" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$ ]]; then
    echo "❌ 版本格式无效: $VERSION（示例: ${EXAMPLE_VERSION}, v1.2.3, v2.0.0-rc.1）" >&2
    exit 1
fi
TARGET_MAJOR="${BASH_REMATCH[1]}"

# 1. 工作区清洁检查（dry-run 仅提示，正式发布阻断）
if [ -n "$(git status --porcelain)" ]; then
    if [ "$DRY_RUN" = true ]; then
        echo "⚠️  [dry-run] 检测到未提交更改（正式发布前需清理或提交）"
    else
        echo "❌ 存在未提交更改，请先提交或清理工作区" >&2
        exit 1
    fi
fi

# 2. 远端仓库与分支推送状态检查
if ! git remote get-url "$REMOTE" >/dev/null 2>&1; then
    echo "❌ 未找到远端仓库: $REMOTE" >&2
    exit 1
fi

CURRENT_BRANCH="$(git rev-parse --abbrev-ref HEAD)"
CURRENT_COMMIT="$(git rev-parse --short HEAD)"
if [ "$CURRENT_BRANCH" = "HEAD" ]; then
    echo "⚠️  当前处于 detached HEAD ($CURRENT_COMMIT)"
elif git rev-parse --abbrev-ref --symbolic-full-name '@{u}' >/dev/null 2>&1; then
    AHEAD_COUNT="$(git rev-list --count '@{u}..HEAD' 2>/dev/null || echo "0")"
    if [ "$AHEAD_COUNT" -gt 0 ]; then
        echo "⚠️  当前分支 $CURRENT_BRANCH 领先上游 ${AHEAD_COUNT} 个提交尚未推送，请确认是否先执行 git push"
    fi
fi

# 3. 收集目标 Go 模块
MODULES=()
if [ ${#SELECTED_MODULES[@]} -eq 0 ]; then
    while IFS= read -r mod; do
        [ -n "$mod" ] && MODULES+=("$mod")
    done < <(find . -name "go.mod" -type f ! -path "./.git/*" ! -path "./go.work*" | sed 's|/go.mod||' | sort)
else
    RAW_MODULES=()
    for spec in "${SELECTED_MODULES[@]}"; do
        clean="${spec#./}"
        clean="${clean%/}"
        if [ -z "$clean" ] || [ "$clean" = "." ]; then
            [ ! -f "./go.mod" ] && echo "❌ 根目录缺少 go.mod" >&2 && exit 1
            RAW_MODULES+=(".")
        elif [ "$clean" = "..." ] || [[ "$clean" == */... ]]; then
            base="${clean%...}"
            base="${base%/}"
            search_dir="."
            [ -n "$base" ] && [ "$base" != "." ] && search_dir="./${base}"
            if [ ! -d "$search_dir" ]; then
                echo "❌ 指定目录不存在: $spec" >&2
                exit 1
            fi
            matched=0
            while IFS= read -r mod; do
                [ -n "$mod" ] && RAW_MODULES+=("$mod") && matched=$((matched + 1))
            done < <(find "$search_dir" -name "go.mod" -type f ! -path "./.git/*" ! -path "./go.work*" | sed 's|/go.mod||' | sort)
            if [ "$matched" -eq 0 ]; then
                echo "❌ 指定子树下未找到任何 go.mod: $spec" >&2
                exit 1
            fi
        else
            if [ ! -f "./${clean}/go.mod" ]; then
                echo "❌ 指定模块不存在或缺少 go.mod: $spec" >&2
                exit 1
            fi
            RAW_MODULES+=("./${clean}")
        fi
    done

    while IFS= read -r mod; do
        [ -n "$mod" ] && MODULES+=("$mod")
    done < <(printf '%s\n' "${RAW_MODULES[@]}" | sort -u)
fi

if [ ${#MODULES[@]} -eq 0 ]; then
    echo "❌ 未找到任何 go.mod 模块" >&2
    exit 1
fi

# 4. 校验 version.go 与本地相对路径 replace
INCLUDES_ROOT=false
REL_REPLACE_COUNT=0
for module in "${MODULES[@]}"; do
    [ "$module" = "." ] && INCLUDES_ROOT=true
    case "$module" in
        */examples|*/examples/*) ;;
        *)
            if grep -q "=> \.\." "${module}/go.mod" 2>/dev/null; then
                REL_REPLACE_COUNT=$((REL_REPLACE_COUNT + 1))
            fi
            ;;
    esac
done

if [ "$INCLUDES_ROOT" = true ] && [ "$TARGET_MAJOR" -le 1 ] && [ -f "$REPO_ROOT/version.go" ]; then
    CODE_VERSION="$(sed -nE 's/^[[:space:]]*Version[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' "$REPO_ROOT/version.go" | head -n 1 || true)"
    if [ -n "$CODE_VERSION" ] && [ "$CODE_VERSION" != "$VERSION" ]; then
        echo "⚠️  version.go 中的 Version=\"$CODE_VERSION\" 与发布版本 \"$VERSION\" 不一致"
    fi
fi

if [ "$REL_REPLACE_COUNT" -gt 0 ]; then
    echo "⚠️  本次目标中有 ${REL_REPLACE_COUNT} 个非示例 go.mod 含有本地相对路径 replace（外部 go get 会忽略 replace）"
fi

echo "📋 发布信息:"
echo "   版本:   $VERSION (major v${TARGET_MAJOR})"
echo "   分支:   $CURRENT_BRANCH ($CURRENT_COMMIT)"
echo "   远端:   $REMOTE"
if [ ${#SELECTED_MODULES[@]} -eq 0 ]; then
    echo "   范围:   全仓 (${#MODULES[@]} 个模块)"
else
    echo "   范围:   指定模块 (${#MODULES[@]} 个)"
fi
[ "$DRY_RUN" = true ] && echo "   模式:   DRY-RUN（不创建、不推送）"
echo ""

if [ "$DRY_RUN" != true ] && [ "$AUTO_CONFIRM" != true ]; then
    read -r -p "确认发布 $VERSION 到 $REMOTE ($CURRENT_BRANCH)? (y/N): " REPLY
    [[ ! "$REPLY" =~ ^[Yy]$ ]] && echo "已取消。" && exit 0
    echo ""
fi

tag_exists() {
    git rev-parse -q --verify "refs/tags/$1" >/dev/null 2>&1
}

CREATED_TAGS=()
FIRST_MODULE_PATH=""
SKIPPED_EXISTS=0
SKIPPED_MAJOR=0
PUSH_COMPLETED=false

# 原子性保护：若打标或推送中途失败，自动清理本次新建的本地标签，避免下次重跑被跳过
cleanup_on_failure() {
    if [ "$DRY_RUN" != true ] && [ "$PUSH_COMPLETED" != true ] && [ ${#CREATED_TAGS[@]} -gt 0 ]; then
        echo "" >&2
        echo "⚠️  发布未完成，正在回滚本次新建的 ${#CREATED_TAGS[@]} 个本地标签..." >&2
        git tag -d "${CREATED_TAGS[@]}" >/dev/null 2>&1 || true
        echo "↩️  已回滚本地标签，请排查错误后重试。" >&2
    fi
}
trap cleanup_on_failure EXIT

for module in "${MODULES[@]}"; do
    prefix="${module#./}"
    [ "$prefix" = "." ] && prefix=""

    mod_path="$(awk '/^module[[:space:]]+/ { gsub(/"/, "", $2); gsub(/\r/, "", $2); print $2; exit }' "${module}/go.mod")"
    mod_major="0"
    if [[ "$mod_path" =~ /v([2-9]|[1-9][0-9]+)$ ]]; then
        mod_major="${BASH_REMATCH[1]}"
    fi

    # 主版本隔离：v2+ 模块只接受匹配的 vN.x.y；v0/v1 模块不接受 v2+
    if [ "$mod_major" -ge 2 ]; then
        if [ "$TARGET_MAJOR" != "$mod_major" ]; then
            SKIPPED_MAJOR=$((SKIPPED_MAJOR + 1))
            [ ${#SELECTED_MODULES[@]} -gt 0 ] && echo "⏭️  跳过主版本不匹配模块: ${prefix:-.} (需要 v${mod_major}.x.y，当前 $VERSION)"
            continue
        fi
    else
        if [ "$TARGET_MAJOR" -ge 2 ]; then
            SKIPPED_MAJOR=$((SKIPPED_MAJOR + 1))
            [ ${#SELECTED_MODULES[@]} -gt 0 ] && echo "⏭️  跳过主版本不匹配模块: ${prefix:-.} (v0/v1 模块不能打 $VERSION)"
            continue
        fi
    fi

    tag_prefix="$prefix"
    if [ "$mod_major" -ge 2 ]; then
        if [ "$tag_prefix" = "v${mod_major}" ]; then
            tag_prefix=""
        else
            tag_prefix="${tag_prefix%/v${mod_major}}"
        fi
    fi

    if [ -z "$tag_prefix" ]; then
        tag_name="$VERSION"
    else
        tag_name="${tag_prefix}/${VERSION}"
    fi

    if tag_exists "$tag_name"; then
        SKIPPED_EXISTS=$((SKIPPED_EXISTS + 1))
        [ ${#SELECTED_MODULES[@]} -gt 0 ] && echo "⏭️  标签已存在: $tag_name"
        continue
    fi

    if [ "$DRY_RUN" = true ]; then
        echo "  [dry-run] + $tag_name"
    else
        git tag -a "$tag_name" -m "Release $tag_name"
        echo "  + $tag_name"
    fi
    CREATED_TAGS+=("$tag_name")
    [ -z "$FIRST_MODULE_PATH" ] && FIRST_MODULE_PATH="$mod_path"
done

echo ""
echo "📊 统计: 待创建/已创建=${#CREATED_TAGS[@]}, 已存在跳过=${SKIPPED_EXISTS}, 主版本不匹配跳过=${SKIPPED_MAJOR}"

if [ ${#CREATED_TAGS[@]} -eq 0 ]; then
    PUSH_COMPLETED=true
    echo "⚠️  没有需要创建的新标签"
    exit 0
fi

if [ "$DRY_RUN" = true ]; then
    echo "✅ Dry-run 完成，未做任何修改。"
    exit 0
fi

echo "📤 推送本次新建的 ${#CREATED_TAGS[@]} 个标签到 $REMOTE..."
git push "$REMOTE" "${CREATED_TAGS[@]}"
PUSH_COMPLETED=true
echo "✅ 发布完成: $VERSION"
echo ""
echo "💡 使用:"
echo "  go get ${FIRST_MODULE_PATH}@${VERSION}"
