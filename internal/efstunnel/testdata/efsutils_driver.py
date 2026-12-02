# Makes an IAM client certificate with efs-utils' own code (create_certificate, which runs
# openssl), at a fixed instant, under a fixed key and credential, for billet's differential
# test (internal/efstunnel/efsutils_test.go), read against efs-utils 78cde8d. Usage:
#   python3 -I efsutils_driver.py <efs-utils checkout> <out dir>
import configparser
import datetime
import os
import shutil
import subprocess
import sys

src, out = sys.argv[1], sys.argv[2]
sys.path.insert(0, os.path.join(src, "src"))

from efs_utils_common import certificate_utils  # noqa: E402
from efs_utils_common.context import MountContext  # noqa: E402

os.makedirs(out, exist_ok=True)
state = os.path.join(out, "state")
shutil.rmtree(state, ignore_errors=True)
os.makedirs(state)

# THE KEY, made once and placed where efs-utils keeps its own, so it uses ours.
key = os.path.join(out, "key.pem")
if not os.path.exists(key):
    subprocess.check_call(["openssl", "genpkey", "-algorithm", "RSA", "-out", key,
                           "-pkeyopt", "rsa_keygen_bits:3072"])
shutil.copy(key, os.path.join(state, "privateKey.pem"))

# EFS-UTILS' OWN KEY LOOKUP, pointed at ours rather than /etc/amazon/efs.
placed = os.path.join(state, "privateKey.pem")
certificate_utils.get_private_key_path = lambda: placed
certificate_utils.check_and_create_private_key = lambda base_path=None: placed

fixed = datetime.datetime(2026, 12, 2, 9, 30, 5)
certificate_utils.get_utc_now = lambda: fixed

ctx = MountContext()
ctx.service = "elasticfilesystem"

config = configparser.ConfigParser()
config.add_section("mount")

creds = {"AccessKeyId": "ASIAEXAMPLEEXAMPLE12",
         "SecretAccessKey": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
         "Token": "IQoJb3JpZ2luX2VjE+/token=="}

certificate_utils.create_certificate(config, "m", "billet", "us-west-2", "fs-0123456789abcdef0", creds,
                                     "fsap-0123456789abcdef0", None, base_path=state)

shutil.copy(os.path.join(state, "m", "certificate.pem"), os.path.join(out, "cert.pem"))
print(os.path.join(out, "cert.pem"))
