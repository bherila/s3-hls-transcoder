# Runbook: encode in a cloud

This sets up an encoder on Cloudflare Containers, AWS Lambda, AWS Batch (Fargate
Spot) or Azure Spot machines for a transcoder that already runs somewhere,
including a shared host that only has cron. How the two work together is in
[docs/CLOUD_ENCODING.md](../docs/CLOUD_ENCODING.md).

> These files are tested offline only. No one has deployed them to a real account
> yet, so expect to adjust something the first time. Provider limits were checked
> on 2026-12-28.

## 1. Choose a provider

| | [Cloudflare](#cloudflare) | [AWS Lambda](#aws-lambda) | [AWS Batch](#aws-batch) | [Azure Spot](#azure-spot) |
| --- | --- | --- | --- | --- |
| **Fits** | Most videos, with the least setup | Short videos | Long videos | Long videos and large batches |
| **Longest encode** | 6 hours | **30 minutes** | 24 hours (the host's own limit) | 24 hours (the host's own limit) |
| **Disk for source and output** | 20 GB as configured, 40 GB at most | 10 GB | 100 GB as configured, 200 GB at most, less the image | The machine's local disk |
| **CPU** | 4 vCPU as configured, 8 at most | 6 vCPU | 8 vCPU as configured, 32 at most | 8 vCPU as configured |
| **Start from idle** | Seconds | Seconds | About a minute, if AWS has Spot capacity | 10 to 15 minutes |
| **Can be interrupted** | Rarely | No | Yes. The encode starts over on another machine | Yes. The encode starts over on another machine |
| **Costs when idle** | The Workers Paid plan | Image storage | Nothing | Nothing for machines |
| **Set up with** | Wrangler | Terraform | Terraform | Terraform |

Cloudflare uses its own tool because its Terraform provider has no resource for
containers.

Measure before choosing Lambda: a video that needs more than 30 minutes wastes
the attempt, and then the host has to encode it.

## 2. Prepare

1. **One version everywhere.** The encoder refuses jobs from another version. Take
   the version tag the host runs from
   [the published images](https://github.com/bherila/s3-hls-transcoder/pkgs/container/s3-hls-transcoder),
   and check out the same tag of this repository.
2. **Bucket keys for the encoder.** Create a separate pair of keys, so they can be
   revoked alone: read-only for the source bucket, read and write for the
   destination bucket.
3. **The settings file** all providers use:

   ```sh
   cp deploy/encoder.env.example.json deploy/encoder.env.json
   chmod 600 deploy/encoder.env.json
   ```

   Fill in the buckets. Several bucket pairs, `HLS_ENCRYPTION` and its key
   variables use the same names and values as on the host. `HOST_WAKE_URL` and
   `HOST_WAKE_TOKEN` are optional: they tell a transcoder that is always running
   that an encode is done. Every value must be a string. Encode settings come with
   each job and don't belong here.

`encoder.env.json`, Terraform state and `*.tfvars` hold secrets, and git ignores
them. Keep the state private and backed up. For more than one operator, use a
remote [backend](https://developer.hashicorp.com/terraform/language/backend) with
encryption and locking.

## 3. Deploy

### Cloudflare

Needs the Workers Paid plan, Node.js and a running Docker, which builds the image
from this checkout.

```sh
cd deploy/cloudflare
wrangler login
wrangler deploy
openssl rand -hex 32                 # the token; keep it for the host
wrangler secret put ENCODE_TOKEN     # paste it
wrangler secret put ENCODER_ENV < ../encoder.env.json
```

Until `ENCODE_TOKEN` is set the Worker refuses every request. Settings for the
host, with the address `wrangler deploy` printed:

```sh
CLOUD_ENCODE_TARGET=https://video-encoder.YOUR-SUBDOMAIN.workers.dev/encode
CLOUD_ENCODE_TOKEN=…
CLOUD_ENCODE_TIMEOUT_SECONDS=21000       # at most 21600, Cloudflare's 6 hours
CLOUD_ENCODE_MAX_SOURCE_BYTES=8000000000
```

The machine size is `INSTANCE` in `wrangler.jsonc`.

### AWS Lambda

Needs Terraform, the AWS CLI signed in with rights to manage ECR, Lambda, IAM and
CloudWatch Logs, and [crane](https://github.com/google/go-containerregistry/tree/main/cmd/crane)
to copy the image. Lambda runs only images in your own registry, for one platform.

```sh
cd deploy/aws-lambda
cat > terraform.tfvars <<'VARS'
region    = "us-east-1"
image_tag = "1.2.3"
VARS
terraform init
terraform apply -target=aws_ecr_repository.encoder    # the registry first

REPO=$(terraform output -raw repository)
aws ecr get-login-password --region us-east-1 |
  crane auth login "${REPO%%/*}" -u AWS --password-stdin
crane copy --platform linux/arm64 ghcr.io/bherila/s3-hls-transcoder:1.2.3 "$REPO:1.2.3"

terraform apply
terraform output -raw host_env       # settings for the host; contains a secret
```

Add to those settings:

```sh
CLOUD_ENCODE_TIMEOUT_SECONDS=2700        # 30 minutes, plus time to start
CLOUD_ENCODE_MAX_SOURCE_BYTES=2000000000 # lower it if encodes reach the time limit
```

If AWS refuses the memory size, the account is limited to 3008 MB. Ask AWS to
raise it, or set `memory_mb = 3008`, which leaves less than 2 vCPU.

### AWS Batch

Runs each encode in its own Fargate Spot container, for videos that are too long
for Lambda. Needs Terraform and the AWS CLI signed in with rights to manage Batch,
IAM, security groups and CloudWatch Logs. The image must be public. The encoder
uses the region's default network; if you deleted it, run
`aws ec2 create-default-vpc` first.

```sh
cd deploy/aws-batch
cat > terraform.tfvars <<'VARS'
region = "us-east-1"
image  = "ghcr.io/bherila/s3-hls-transcoder:1.2.3"
VARS
terraform init
terraform apply
terraform output -raw host_env       # settings for the host; contains a secret
```

**Check the Spot quota.** New accounts can start with a low one. In the AWS console,
open **Service Quotas**, then **AWS Fargate**, and look at **Fargate Spot vCPU
resource count**. It must cover `vcpu` times `max_machines`, 16 by default. Below 8
no job starts, and the host encodes the video itself after 30 minutes. Until the
quota is raised you can set `vcpu = 4`.

Add to those settings:

```sh
CLOUD_ENCODE_TIMEOUT_SECONDS=14400       # includes waiting for Spot capacity, and starting over
```

The default is an Arm machine with 8 vCPU and 16 GB of memory. With `vcpu = 16`,
also set `memory_mb = 32768`, the least Fargate allows.

### Azure Spot

Needs Terraform and the Azure CLI, signed in with rights to create resources, role
assignments and an app registration. The image must be public.

```sh
cd deploy/azure-batch
cat > terraform.tfvars <<'VARS'
subscription_id = "00000000-0000-0000-0000-000000000000"
location        = "eastus"
account_name    = "myvideoencoder"
image           = "ghcr.io/bherila/s3-hls-transcoder:1.2.3"
VARS
az login
terraform init
terraform apply
terraform output -raw host_env       # settings for the host; contains a secret
```

**Check the Spot quota.** New Batch accounts can start with
[zero Spot cores](https://learn.microsoft.com/en-us/azure/batch/batch-quota-limit).
In the portal, open the Batch account, then **Quotas**, and request at least 8
Spot vCPUs per machine (`max_machines` defaults to 2). Until then jobs wait, and
the host encodes them itself after 30 minutes.

Add to those settings:

```sh
CLOUD_ENCODE_TIMEOUT_SECONDS=14400       # includes the start, and starting over
```

## 4. Connect the host

Put the settings into the host's environment, with a low limit at first:

```sh
CLOUD_ENCODE_MAX_JOBS=1
```

If the host can't encode, because it has no ffmpeg or stops long processes, also
set `CLOUD_ENCODE_FALLBACK=none` and leave out `CLOUD_ENCODE_MAX_SOURCE_BYTES`,
which that setting doesn't allow. Videos over the provider's limits then never
finish and end in a tombstone.

Restart the transcoder, or wait for the next cron run. Wrong settings stop it at
startup with a message that names them.

## 5. Try one short video

Upload a clip of about 30 seconds. The host logs:

1. `source sent to the cloud encoder`
2. `cloud encode published`

Between them the encoder logs `downloading` and `cloud encode uploaded`:

| Provider | Logs |
| --- | --- |
| Cloudflare | Dashboard, **Workers & Pages**, `video-encoder`, **Logs** and **Containers** |
| AWS Lambda | `aws logs tail /aws/lambda/video-encoder --follow` |
| AWS Batch | `aws logs tail /aws/batch/video-encoder --follow`. Jobs that have not started are in the console under **AWS Batch**, **Jobs** |
| Azure | Portal, the Batch account, **Jobs**, `video-encoder`, the task's `stdout.txt` and `stderr.txt` |

Play the result. Then try the longest video you expect, note how long it took,
and set `CLOUD_ENCODE_MAX_SOURCE_BYTES` and `CLOUD_ENCODE_MAX_JOBS` from that.

## Watch it

- Alert on the host's log line `cloud encode failed`. It carries the reason. Unless
  the fallback is off, the video is still encoded, only later.
- `pending` in the host's `run complete` line counts sources that wait for a cloud
  encode. It should go back to 0.
- Set a budget alert with the provider. What limits spending here is
  `CLOUD_ENCODE_MAX_JOBS` (encodes at once), `CLOUD_ENCODE_TIMEOUT_SECONDS` (the
  length of each), one attempt per video while the host can take over, and
  `max_machines` on AWS Batch and Azure. An alert only tells you; it stops nothing.

## Update to a new version

An encode that is open while the versions differ can fail and start over on the
host, so drain first:

1. Set `CLOUD_ENCODE_MAX_JOBS=0` on the host and wait for `pending: 0`.
2. Update the encoder:
   - **Cloudflare**: check out the new tag, then `wrangler deploy`.
   - **AWS Lambda**: `crane copy` the new tag, change `image_tag`, `terraform apply`.
   - **AWS Batch**: change `image`, `terraform apply`.
   - **Azure**: change `image`, `terraform apply`, and copy the new
     `CLOUD_ENCODE_IMAGE` to the host.
3. Update the host to the same version and restore `CLOUD_ENCODE_MAX_JOBS`.

## Replace keys

- **Bucket keys or anything else in `encoder.env.json`**: drain as above, change
  the file, then `terraform apply`, or `wrangler secret put ENCODER_ENV` again. On
  Azure this replaces the job, which would stop running encodes.
- **The host's keys**: `wrangler secret put ENCODE_TOKEN`,
  `terraform apply -replace=aws_iam_access_key.host` or
  `terraform apply -replace=azuread_application_password.host`, then copy the new
  value to the host. Encodes that already run are not affected.

## Turn it off

1. Set `CLOUD_ENCODE_MAX_JOBS=0` and wait for `pending: 0`. In an emergency, skip
   the wait: the host encodes what was open once `CLOUD_ENCODE_TARGET` is gone.
2. Remove the `CLOUD_ENCODE_…` settings. If the host relied on
   `CLOUD_ENCODE_FALLBACK=none`, new videos wait until something can encode them.
3. Remove the encoder: `terraform destroy`, or `wrangler delete`. Published videos
   are in your bucket and stay.
4. Revoke the encoder's bucket keys.

## Troubleshooting

| The host says | Cause |
| --- | --- |
| `dispatch failed: HTTP 401` or `403` | The host's keys are wrong or were replaced. For Azure, a new role assignment can take several minutes to work |
| `dispatch failed: HTTP 404` | Wrong target. For Cloudflare, the path `/encode` is missing |
| `dispatch failed: HTTP 502` | Cloudflare could not start the container. The Worker's log says why, usually `ENCODER_ENV` |
| `no cloud encoder took the job` | The encoder can't start: look at its log. For Azure, check the Spot quota and the pool's resize errors. For AWS Batch, a job that stays `RUNNABLE` waits for quota or Spot capacity |
| `run the same image on both` | The two sides run different versions |
| `this encoder's source bucket differs` or `HLS encryption settings differ` | `encoder.env.json` doesn't match the host |
| A time limit, or `did not finish in time` | The video is too long for the provider or for `CLOUD_ENCODE_TIMEOUT_SECONDS`. Lower `CLOUD_ENCODE_MAX_SOURCE_BYTES` |
| `no space left on device` | The source and its output exceed the encoder's disk |
| Nothing is sent | `CLOUD_ENCODE_MAX_JOBS` is reached, the source is over `CLOUD_ENCODE_MAX_SOURCE_BYTES`, or it already failed once in the cloud |

The host encodes a video that failed once, even after the cause is fixed, so check
the fix with a different clip.

## Check changes to these files

```sh
terraform fmt -check -recursive deploy
for module in aws-lambda aws-batch azure-batch; do
  terraform -chdir=deploy/$module init -backend=false && terraform -chdir=deploy/$module test
done
node --test deploy/cloudflare/worker.test.mjs
```

None of it needs an account. CI runs the same.
