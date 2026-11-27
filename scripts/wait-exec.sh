#!/bin/bash
# 等待一个执行会话结束：wait-exec.sh <短名>
# 按 PID 等（ps 精确匹配 argv），不用 pgrep -f —— 模式会匹配到等待脚本自己的命令行，永远不退出。
name="$1"
[ -n "$name" ] || { echo "用法：$0 <短名>"; exit 2; }
find_pid() { ps -eo pid=,args= | awk -v n="$name" '$2 ~ /python3$/ && $3=="scripts/claude-exec-loop.py" && $5==n {print $1; exit}'; }
pid=""
for _ in $(seq 1 30); do pid=$(find_pid); [ -n "$pid" ] && break; sleep 2; done
[ -n "$pid" ] || { echo "未找到执行会话 $name"; exit 1; }
while kill -0 "$pid" 2>/dev/null; do sleep 15; done
echo "执行会话 $name（PID $pid）已结束"
