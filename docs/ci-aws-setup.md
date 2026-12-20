# Running the contract test against real S3 in CI

The `s3` workflow (`.github/workflows/s3.yml`) runs `make integration` against a real bucket
nightly, on every push to `main`, and on demand. It is skipped until the three repository
variables below are set. It authenticates with GitHub OIDC, so no AWS keys are stored in GitHub,
and it never runs on pull requests.

Set these once in your shell and the commands below can be pasted as they are:

```sh
BUCKET=dibs-contract-test-$(openssl rand -hex 4)   # any unused bucket name
REGION=us-east-1                                    # any region; us-east-1 is the cheapest
ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text)
```

## What the test does in the bucket

Every run writes, reads and deletes a few dozen small objects under
`dibs-contract-test/<random>/` and deletes everything under that prefix when it finishes, even on
failure. It uses only these S3 calls (see `internal/lock/contract_integration_test.go` and
`internal/lock/lock.go`):

| S3 call | IAM action | Used for |
| --- | --- | --- |
| `PutObject` (plain, `If-None-Match: *`, `If-Match`) | `s3:PutObject` | acquire, takeover, renew |
| `GetObject` | `s3:GetObject` | read a lock |
| `DeleteObject` (plain, `If-Match`) | `s3:DeleteObject` | release, cleanup |
| `ListObjectsV2` with the run's prefix | `s3:ListBucket` | `List`, cleanup |

It does not create, head or configure the bucket.

## 1. Create the bucket

```sh
if [ "$REGION" = us-east-1 ]; then
  aws s3api create-bucket --bucket "$BUCKET" --region "$REGION"
else
  aws s3api create-bucket --bucket "$BUCKET" --region "$REGION" \
    --create-bucket-configuration LocationConstraint="$REGION"
fi

aws s3api put-public-access-block --bucket "$BUCKET" --public-access-block-configuration \
  BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true
```

Leave versioning off. Optional safety net: expire anything a crashed run left behind after a day.

```sh
aws s3api put-bucket-lifecycle-configuration --bucket "$BUCKET" --lifecycle-configuration '{
  "Rules": [{
    "ID": "expire-dibs-contract-test",
    "Status": "Enabled",
    "Filter": {"Prefix": "dibs-contract-test/"},
    "Expiration": {"Days": 1}
  }]
}'
```

## 2. Add GitHub's OIDC provider to IAM (once per AWS account)

Check whether it is already there:

```sh
aws iam list-open-id-connect-providers | grep token.actions.githubusercontent.com
```

If not, add it:

```sh
aws iam create-open-id-connect-provider \
  --url https://token.actions.githubusercontent.com \
  --client-id-list sts.amazonaws.com
```

No thumbprint is needed: AWS checks this provider's certificate against its own trusted root CAs.
Older AWS CLI versions require `--thumbprint-list`; upgrade the CLI rather than pinning one.

## 3. Create the role

The role trusts only tokens for this repository's `main` branch.

This repository uses GitHub's immutable OIDC subject format, which includes the owner and
repository IDs, so the subject is `repo:hachibu@10385848/dibs@1503797391:ref:refs/heads/main`
and not `repo:hachibu/dibs:ref:refs/heads/main`. Check the prefix before you create the role:

```sh
gh api repos/hachibu/dibs/actions/oidc/customization/sub --jq .sub_claim_prefix
# repo:hachibu@10385848/dibs@1503797391
```

A job that does not use an environment and was not started by `pull_request` gets the subject
`<prefix>:ref:<GITHUB_REF>` ([GitHub OIDC reference, "Filtering for a specific
branch"](https://docs.github.com/en/actions/reference/security/oidc)). Each trigger of this
workflow has `GITHUB_REF` = `refs/heads/main`: a push to `main`, a scheduled run (always on the
last commit of the default branch, per [Events that trigger
workflows](https://docs.github.com/en/actions/writing-workflows/choosing-when-your-workflow-runs/events-that-trigger-workflows#schedule)),
and a `workflow_dispatch` run started on `main`. A manual run on another branch would get a
different subject and be refused, so the workflow skips the job for any ref other than `main`.

```sh
SUB="$(gh api repos/hachibu/dibs/actions/oidc/customization/sub --jq .sub_claim_prefix):ref:refs/heads/main"

cat > trust.json <<JSON
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Principal": {
      "Federated": "arn:aws:iam::${ACCOUNT_ID}:oidc-provider/token.actions.githubusercontent.com"
    },
    "Action": "sts:AssumeRoleWithWebIdentity",
    "Condition": {
      "StringEquals": {
        "token.actions.githubusercontent.com:aud": "sts.amazonaws.com",
        "token.actions.githubusercontent.com:sub": "${SUB}"
      }
    }
  }]
}
JSON

cat > permissions.json <<JSON
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "ListTheTestBucket",
      "Effect": "Allow",
      "Action": "s3:ListBucket",
      "Resource": "arn:aws:s3:::${BUCKET}"
    },
    {
      "Sid": "ObjectsUnderTheTestPrefix",
      "Effect": "Allow",
      "Action": ["s3:GetObject", "s3:PutObject", "s3:DeleteObject"],
      "Resource": "arn:aws:s3:::${BUCKET}/dibs-contract-test/*"
    }
  ]
}
JSON

aws iam create-role --role-name dibs-ci-contract-test \
  --assume-role-policy-document file://trust.json \
  --max-session-duration 3600
aws iam put-role-policy --role-name dibs-ci-contract-test \
  --policy-name dibs-contract-test-bucket \
  --policy-document file://permissions.json
```

`s3:ListBucket` has no `s3:prefix` condition on purpose. Without `s3:ListBucket` on the bucket, S3
answers a `GetObject` or `DeleteObject` for a missing key with `403 AccessDenied` instead of
`404 NoSuchKey`, and dibs relies on `NoSuchKey` to tell "no lock" from an error. A prefix condition
does not apply to those requests (they carry no `s3:prefix`), so it would break the test. Listing is
harmless here because the bucket holds nothing but test objects.

## 4. Turn the workflow on

```sh
gh variable set DIBS_TEST_BUCKET   --repo hachibu/dibs --body "$BUCKET"
gh variable set DIBS_TEST_REGION   --repo hachibu/dibs --body "$REGION"
gh variable set DIBS_TEST_ROLE_ARN --repo hachibu/dibs \
  --body "arn:aws:iam::${ACCOUNT_ID}:role/dibs-ci-contract-test"
```

These are variables, not secrets: none of them grants access on its own.

## 5. First run

```sh
gh workflow run s3.yml --repo hachibu/dibs --ref main
sleep 5
gh run watch --repo hachibu/dibs "$(gh run list --repo hachibu/dibs --workflow s3.yml --limit 1 --json databaseId --jq '.[0].databaseId')"
```

A failing scheduled or push run opens an issue titled "Real-S3 contract test failed" (or comments
on the open one). Manual runs only fail the run.

## Cost

Each run makes a few hundred requests and stores a few KB for seconds. At S3 Standard prices
(about $0.005 per 1,000 PUT/LIST and $0.0004 per 1,000 GET in us-east-1), one run a night plus a run
per push to `main` comes to well under $0.10 a month. IAM, STS and OIDC are free.

## Turning it off

Delete any one of the variables and the job is skipped again:

```sh
gh variable delete DIBS_TEST_ROLE_ARN --repo hachibu/dibs
```

To remove everything: `aws iam delete-role-policy --role-name dibs-ci-contract-test --policy-name
dibs-contract-test-bucket`, `aws iam delete-role --role-name dibs-ci-contract-test`, and
`aws s3 rb "s3://$BUCKET" --force`.
