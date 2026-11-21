"""RM2Video ML workers.

Python owns the GPU- and model-heavy steps (panel segmentation, OCR,
keyframe generation with LoRA/IP-Adapter, consistency checks). It talks to
the Go orchestrator only through the JSON contracts in /contracts.
"""
