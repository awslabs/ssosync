#!/usr/bin/env python3
"""
#447 SCIM endpoint on the api.aws hostname: the SCIMEndpointUrl AllowedPattern
in template.yaml and the four quick-starts must accept both endpoint forms
(IPv4-only amazonaws.com and dual-stack api.aws) and reject other values.
CloudFormation applies AllowedPattern to the whole value, so re.fullmatch is
used. Run by `make test-cicd`.
"""
import os
import re
import unittest
import yaml

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "..")
TEMPLATES = [
    "template.yaml",
    "quick-start/single-account.yaml",
    "quick-start/single-account-attribute-map.yaml",
    "quick-start/next-gen/single-account.yaml",
    "quick-start/next-gen/single-account-attribute-map.yaml",
]
TENANT = "Hw00000000-0000-4000-8000-000000000000"  # synthetic, same shape as a real id


class CfnLoader(yaml.SafeLoader):
    pass


CfnLoader.add_multi_constructor("!", lambda loader, suffix, node: None)


def pattern(rel):
    with open(os.path.join(ROOT, rel)) as f:
        doc = yaml.load(f, Loader=CfnLoader)
    return doc["Parameters"]["SCIMEndpointUrl"]["AllowedPattern"]


class ScimEndpointPatternTest(unittest.TestCase):
    def check(self, rel, value, want):
        got = re.fullmatch(pattern(rel), value) is not None
        self.assertEqual(got, want, f"{rel}: {value!r}")

    def test_accepts_both_forms(self):
        for rel in TEMPLATES:
            for region in ("us-east-2", "eu-west-1", "us-gov-west-1"):
                for host in ("amazonaws.com", "api.aws"):
                    for tail in ("/scim/v2", "/scim/v2/"):
                        self.check(rel, f"https://scim.{region}.{host}/{TENANT}{tail}", True)

    def test_rejects_bad_values(self):
        bad = [
            f"http://scim.us-east-2.amazonaws.com/{TENANT}/scim/v2",       # not https
            f"http://scim.us-east-2.api.aws/{TENANT}/scim/v2",
            f"https://scim.us-east-2.example.com/{TENANT}/scim/v2",        # other host
            f"https://scim.us-east-2.api.aws.example.com/{TENANT}/scim/v2",
            f"https://scim.us-east-2.amazonaws.com.evil.test/{TENANT}/scim/v2",
            f"https://evil.test/scim.us-east-2.api.aws/{TENANT}/scim/v2",
            f"https://scim.us-east-2.api.aws/{TENANT}",                    # no /scim/v2
            f"https://scim.us-east-2.amazonaws.com/{TENANT}/scim",
            f"https://scim.us-east-2.api.aws/{TENANT}/scim/v2/extra",
            "https://scim.us-east-2.api.aws//scim/v2",                     # no tenant id
            "",
        ]
        for rel in TEMPLATES:
            for value in bad:
                self.check(rel, value, False)

    def test_patterns_agree(self):
        # The quick-starts carry the endpoint branch of template.yaml's pattern.
        ref = pattern("template.yaml")
        for rel in TEMPLATES[1:]:
            self.assertIn(pattern(rel), ref, rel)


if __name__ == "__main__":
    unittest.main()
