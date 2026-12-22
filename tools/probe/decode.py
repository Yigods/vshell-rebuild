"""把 mitm.py 抓到的 hex 日志按帧切开，用 md5hex(salt) 派生密钥做 AES-256-GCM 解出来。
用法: python3 decode.py <salt> < mitm.log
"""
import sys

# 纯 python AES-GCM 需要 cryptography；容器里没有就用 go 版
