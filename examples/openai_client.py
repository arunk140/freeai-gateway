#!/usr/bin/env python3
"""Example: use freeai-gateway with the official OpenAI Python SDK.

    pip install openai
    python examples/openai_client.py
    python examples/openai_client.py --stream
    python examples/openai_client.py --model "hf/Jamesb040/Uncensored-Text-Hermes-3-Llama-3.2-3B"

Environment:
    GATEWAY_KEY   required fixed bearer token (GATEWAY_API_KEY also accepted)
    GATEWAY_URL   default http://localhost:8080/v1
"""

from __future__ import annotations

import argparse
import json
import os
import sys

try:
    from openai import OpenAI
except ImportError:  # pragma: no cover
    sys.exit("Install the SDK first: pip install openai")


def main() -> None:
    parser = argparse.ArgumentParser(description="freeai-gateway OpenAI SDK example")
    parser.add_argument("--model", default="auto", help="model id, 'auto', or provider/model hint")
    parser.add_argument("--stream", action="store_true", help="stream the response")
    parser.add_argument(
        "prompt",
        nargs="?",
        default="Write a two-line noir opening.",
        help="user prompt",
    )
    args = parser.parse_args()

    api_key = os.environ.get("GATEWAY_KEY") or os.environ.get("GATEWAY_API_KEY")
    if not api_key:
        sys.exit("Set GATEWAY_KEY (the gateway's fixed bearer token) first.")

    client = OpenAI(
        base_url=os.environ.get("GATEWAY_URL", "http://localhost:8080/v1"),
        api_key=api_key,
    )

    models = client.models.list()
    print(f"gateway offers {len(models.data)} models", file=sys.stderr)
    hf_models = [m.id for m in models.data if m.id.startswith("hf/")]
    print(f"hugging face space models: {hf_models}", file=sys.stderr)

    if args.stream:
        stream = client.chat.completions.create(
            model=args.model,
            messages=[{"role": "user", "content": args.prompt}],
            max_tokens=256,
            stream=True,
        )
        for chunk in stream:
            if chunk.choices and chunk.choices[0].delta.content:
                print(chunk.choices[0].delta.content, end="", flush=True)
        print()
        return

    response = client.chat.completions.create(
        model=args.model,
        messages=[{"role": "user", "content": args.prompt}],
        max_tokens=256,
    )
    print(response.choices[0].message.content)
    # The gateway adds a non-standard x_gateway field; the SDK keeps unknown fields.
    gateway_meta = getattr(response, "x_gateway", None)
    if gateway_meta is not None:
        try:
            print("\n-- gateway --", file=sys.stderr)
            print(json.dumps(gateway_meta, indent=2, default=str), file=sys.stderr)
        except TypeError:
            print(gateway_meta, file=sys.stderr)


if __name__ == "__main__":
    main()
