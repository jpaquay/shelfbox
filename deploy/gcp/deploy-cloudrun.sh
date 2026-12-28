#!/usr/bin/env bash
set -euo pipefail

# ==============================================================================
# ShelfBox Serverless Cloud Run + Firestore + GCS Deploy Script
# - Passes explicit --project / --region flags everywhere (never mutates gcloud config).
# - Supports --dry-run and --skip-build.
# ==============================================================================

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

RUN_PROJECT="${RUN_PROJECT:-}"
CICD_PROJECT="${CICD_PROJECT:-${RUN_PROJECT}}"
REGION="${REGION:-europe-west1}"
SERVICE_NAME="${SERVICE_NAME:-shelfbox}"
GAR_REPO="${GAR_REPO:-shelfbox}"
SERVICE_ACCOUNT="${SERVICE_ACCOUNT:-}"
ACCOUNT="${ACCOUNT:-${GCLOUD_ACCOUNT:-}}"
FIRESTORE_DATABASE_ID="${FIRESTORE_DATABASE_ID:-(default)}"
GCS_BUCKET="${GCS_BUCKET:-}"
AUTH_MODE="${AUTH_MODE:-firebase}"
FIREBASE_PROJECT_ID="${FIREBASE_PROJECT_ID:-${RUN_PROJECT}}"
FIREBASE_API_KEY="${FIREBASE_API_KEY:-}"
FIREBASE_AUTH_DOMAIN="${FIREBASE_AUTH_DOMAIN:-}"
FIREBASE_APP_ID="${FIREBASE_APP_ID:-}"
PUBLIC_BASE_URL="${PUBLIC_BASE_URL:-}"
ALLOWED_ORIGINS="${ALLOWED_ORIGINS:-}"
GEMINI_SERVER_BACKEND="${GEMINI_SERVER_BACKEND:-vertex}"
VERTEX_PROJECT_ID="${VERTEX_PROJECT_ID:-${RUN_PROJECT}}"
VERTEX_LOCATION="${VERTEX_LOCATION:-global}"
GEMINI_VISION_MODEL="${GEMINI_VISION_MODEL:-gemini-4-helium}"
GEMINI_SUMMARY_MODEL="${GEMINI_SUMMARY_MODEL:-gemini-3.5-flash-lite}"
GEMINI_LIVE_MODEL="${GEMINI_LIVE_MODEL:-gemini-live-1}"
GEMINI_LIVE_VOICE="${GEMINI_LIVE_VOICE:-Puck}"
ENABLE_GEMINI_SEARCH_GROUNDING="${ENABLE_GEMINI_SEARCH_GROUNDING:-false}"
GEMINI_SUMMARY_THINKING_LEVEL="${GEMINI_SUMMARY_THINKING_LEVEL:-minimal}"
GEMINI_SUMMARY_MAX_OUTPUT_TOKENS="${GEMINI_SUMMARY_MAX_OUTPUT_TOKENS:-256}"
ALLOW_SERVER_GEMINI_KEY="${ALLOW_SERVER_GEMINI_KEY:-true}"
MOUNT_GEMINI_API_KEY_SECRET="${MOUNT_GEMINI_API_KEY_SECRET:-auto}"
STARTER_SCAN_LIMIT="${STARTER_SCAN_LIMIT:-5}"
STARTER_VOICE_LIMIT="${STARTER_VOICE_LIMIT:-5}"
STARTER_QUICK_SCAN_LIMIT="${STARTER_QUICK_SCAN_LIMIT:-25}"
SERVER_DAILY_SCAN_CAP="${SERVER_DAILY_SCAN_CAP:-40}"
SERVER_DAILY_VOICE_CAP="${SERVER_DAILY_VOICE_CAP:-25}"
SERVER_DAILY_QUICK_SCAN_CAP="${SERVER_DAILY_QUICK_SCAN_CAP:-250}"
SERVER_DAILY_ENRICH_CAP="${SERVER_DAILY_ENRICH_CAP:-100}"
SERVER_DAILY_GROUNDING_CAP="${SERVER_DAILY_GROUNDING_CAP:-50}"
ENRICH_MISSING_BATCH_LIMIT="${ENRICH_MISSING_BATCH_LIMIT:-200}"
UNLIMITED_EMAILS="${UNLIMITED_EMAILS:-}"
USER_QUOTA_OVERRIDES="${USER_QUOTA_OVERRIDES:-}"
SCAN_DEFAULT_MODE="${SCAN_DEFAULT_MODE:-single_shelf}"
SCAN_MAX_DIM_SINGLE_SHELF="${SCAN_MAX_DIM_SINGLE_SHELF:-2560}"
SCAN_MAX_DIM_FULL_SHELF="${SCAN_MAX_DIM_FULL_SHELF:-3400}"
SCAN_MAX_DIM_QUICK_IDENTIFY="${SCAN_MAX_DIM_QUICK_IDENTIFY:-1600}"
SCAN_MAX_DIM_COVER="${SCAN_MAX_DIM_COVER:-1200}"
SCAN_POLL_INTERVAL_MS="${SCAN_POLL_INTERVAL_MS:-2000}"
SCAN_STREAM_KEEPALIVE_SEC="${SCAN_STREAM_KEEPALIVE_SEC:-10}"
VISION_SINGLE_SHELF_RESOLUTION="${VISION_SINGLE_SHELF_RESOLUTION:-high}"
VISION_FULL_SHELF_RESOLUTION="${VISION_FULL_SHELF_RESOLUTION:-ultra_high}"
VISION_TILE_TIMEOUT_SEC="${VISION_TILE_TIMEOUT_SEC:-75}"
VISION_TILE_MAX_RETRIES="${VISION_TILE_MAX_RETRIES:-2}"
VISION_TILE_RETRY_BASE_MS="${VISION_TILE_RETRY_BASE_MS:-500}"
VISION_TILE_WORKERS="${VISION_TILE_WORKERS:-4}"
VISION_BOOKS_PER_TILE="${VISION_BOOKS_PER_TILE:-20}"
VISION_MAX_TILES="${VISION_MAX_TILES:-14}"
VISION_TRIAGE_TIMEOUT_SEC="${VISION_TRIAGE_TIMEOUT_SEC:-12}"
VISION_SINGLE_TRIAGE_TIMEOUT_SEC="${VISION_SINGLE_TRIAGE_TIMEOUT_SEC:-8}"
HTTP_WRITE_TIMEOUT_SEC="${HTTP_WRITE_TIMEOUT_SEC:-240}"

TAG="${TAG:-$(git -C "${REPO_ROOT}" rev-parse --short HEAD 2>/dev/null || date +%Y%m%d%H%M)}"

DRY_RUN=false
SKIP_BUILD=false
while [[ $# -gt 0 ]]; do
  arg="$1"
  case "$arg" in
    --dry-run) DRY_RUN=true; shift ;;
    --skip-build) SKIP_BUILD=true; shift ;;
    --account=*) ACCOUNT="${arg#--account=}"; shift ;;
    --account)
      if [[ $# -lt 2 ]]; then
        echo "ERROR: --account requires a value" >&2
        exit 1
      fi
      ACCOUNT="$2"
      shift 2
      ;;
    -h|--help)
      cat <<EOF
Usage: RUN_PROJECT=<gcp-project-id> $0 [--dry-run] [--skip-build] [--account=<email>]

Environment variables:
  RUN_PROJECT                      Target GCP project ID for Cloud Run & Firestore (required)
  CICD_PROJECT                     GCP project hosting Cloud Build & Artifact Registry (default: RUN_PROJECT)
  REGION                           GCP region (default: europe-west1)
  SERVICE_NAME                     Cloud Run service name (default: shelfbox)
  GAR_REPO                         Artifact Registry Docker repository (default: shelfbox)
  SERVICE_ACCOUNT                  Runtime service account email
  ACCOUNT                          Explicit gcloud account email passed via --account (never mutates global config)
  FIRESTORE_DATABASE_ID            Firestore database ID (default: (default))
  GCS_BUCKET                       Cloud Storage bucket for covers & scan photos (default: <RUN_PROJECT>-shelfbox-media)
  AUTH_MODE                        firebase or none (default: firebase)
  FIREBASE_PROJECT_ID              Firebase project ID (default: RUN_PROJECT)
  FIREBASE_API_KEY                 Firebase Web App API key
  FIREBASE_AUTH_DOMAIN             Firebase Auth domain (default: <FIREBASE_PROJECT_ID>.firebaseapp.com)
  FIREBASE_APP_ID                  Firebase Web App ID
  PUBLIC_BASE_URL                  Public HTTPS base URL (e.g. https://books.example.com)
  ALLOWED_ORIGINS                  Comma-separated WebSocket allowed origins
  GEMINI_SERVER_BACKEND            vertex (ADC default), aistudio, or auto
  VERTEX_PROJECT_ID                GCP project for Vertex AI ADC (default: RUN_PROJECT)
  VERTEX_LOCATION                  Vertex AI location (default: global)
  GEMINI_VISION_MODEL              Default vision model (default: gemini-4-helium; Vertex maps to gemini-4-hydrogen)
  ENABLE_GEMINI_SEARCH_GROUNDING   true or false (default: false)
  GEMINI_SUMMARY_THINKING_LEVEL    minimal, low, medium, or high (default: minimal)
  GEMINI_SUMMARY_MAX_OUTPUT_TOKENS Max summary output tokens (default: 256)
  SERVER_DAILY_ENRICH_CAP          Daily global server enrichment summary cap (default: 100)
  SERVER_DAILY_GROUNDING_CAP       Daily global grounding query cap (default: 50)
  SERVER_DAILY_QUICK_SCAN_CAP      Daily global single-cover scan cap (default: 250)
  ENRICH_MISSING_BATCH_LIMIT       Max items queued per bulk enrich request (default: 200)
  STARTER_QUICK_SCAN_LIMIT         Starter single-cover scan allowance per account (default: 25)
  UNLIMITED_EMAILS                 Comma-separated verified Google emails with unlimited server-key quota
  USER_QUOTA_OVERRIDES             Per-email starter overrides (email:scans:voice or email:scans:voice:quick)
  SCAN_DEFAULT_MODE                Default bookshelf scan mode: single_shelf or full_shelf (default: single_shelf)
  SCAN_MAX_DIM_SINGLE_SHELF        Max client upload px for single_shelf mode (default: 2560)
  SCAN_MAX_DIM_FULL_SHELF          Max client upload px for full_shelf mode (default: 3400)
  SCAN_MAX_DIM_QUICK_IDENTIFY      Max client upload px for quick single-cover ID (default: 1600)
  SCAN_MAX_DIM_COVER               Max client upload px for item cover uploads (default: 1200)
  SCAN_POLL_INTERVAL_MS            UI polling interval in ms for active scans (default: 2000)
  SCAN_STREAM_KEEPALIVE_SEC        SSE heartbeat interval in seconds during POST /api/scans (default: 10)
  VISION_SINGLE_SHELF_RESOLUTION   Media resolution for single_shelf tiles (default: high)
  VISION_FULL_SHELF_RESOLUTION     Media resolution for full_shelf tiles (default: ultra_high)
  VISION_TILE_TIMEOUT_SEC          Per-tile Pass 2 Gemini call timeout in seconds (default: 75)
  VISION_TILE_MAX_RETRIES          Max retries per Pass 2 tile on timeout/transient error (default: 2)
  VISION_TILE_RETRY_BASE_MS        Base exponential backoff delay in ms for tile retries (default: 500)
  VISION_TILE_WORKERS              Max concurrent Pass 2 tile workers (default: 4)
  VISION_BOOKS_PER_TILE            Target spines per horizontal tile split (default: 20)
  VISION_MAX_TILES                 Hard cap on horizontal tiles per shelf scan (default: 14)
  VISION_TRIAGE_TIMEOUT_SEC        Pass 0 bookshelf triage timeout in seconds (default: 12)
  VISION_SINGLE_TRIAGE_TIMEOUT_SEC Pass 0 single-cover triage timeout in seconds (default: 8)
  HTTP_WRITE_TIMEOUT_SEC           HTTP server WriteTimeout in seconds (default: 240)
  MOUNT_GEMINI_API_KEY_SECRET      auto (skips AI Studio secret in vertex mode), true, or false
  TAG                              Image tag (default: git short SHA)
EOF
      exit 0
      ;;
    *)
      echo "Unknown option: $arg" >&2
      exit 1
      ;;
  esac
done

if [[ -z "${RUN_PROJECT}" ]]; then
  echo "ERROR: RUN_PROJECT is required (e.g. RUN_PROJECT=my-gcp-project $0 --dry-run)." >&2
  exit 1
fi

CICD_PROJECT="${CICD_PROJECT:-${RUN_PROJECT}}"
GCS_BUCKET="${GCS_BUCKET:-${RUN_PROJECT}-shelfbox-media}"
FIREBASE_PROJECT_ID="${FIREBASE_PROJECT_ID:-${RUN_PROJECT}}"
FIREBASE_AUTH_DOMAIN="${FIREBASE_AUTH_DOMAIN:-${FIREBASE_PROJECT_ID}.firebaseapp.com}"
VERTEX_PROJECT_ID="${VERTEX_PROJECT_ID:-${RUN_PROJECT}}"
IMAGE_URI="${REGION}-docker.pkg.dev/${CICD_PROJECT}/${GAR_REPO}/${SERVICE_NAME}:${TAG}"

ACCOUNT_ARGS=()
if [[ -n "${ACCOUNT}" ]]; then
  ACCOUNT_ARGS=(--account="${ACCOUNT}")
fi

run_cmd() {
  if [[ "$DRY_RUN" == "true" ]]; then
    printf '[dry-run]'
    printf ' %q' "$@"
    printf '\n'
  else
    "$@"
  fi
}

echo "==> Target: project=${RUN_PROJECT} region=${REGION} service=${SERVICE_NAME} image=${IMAGE_URI}"

if [[ "$DRY_RUN" == "false" ]]; then
  if [[ -n "${ACCOUNT}" ]]; then
    echo "==> Using explicit gcloud account: ${ACCOUNT}"
  else
    ACTIVE_ACCOUNT="$(gcloud auth list --filter=status:ACTIVE --format='value(account)' | head -n1 || true)"
    if [[ -z "${ACTIVE_ACCOUNT}" ]]; then
      echo "ERROR: No active gcloud account. Run 'gcloud auth login' or pass --account." >&2
      exit 1
    fi
    echo "==> Authenticated as: ${ACTIVE_ACCOUNT}"
  fi
fi

echo "==> Ensuring required APIs on ${RUN_PROJECT}"
run_cmd gcloud services enable \
  "${ACCOUNT_ARGS[@]}" \
  run.googleapis.com \
  firestore.googleapis.com \
  storage.googleapis.com \
  secretmanager.googleapis.com \
  firebase.googleapis.com \
  identitytoolkit.googleapis.com \
  aiplatform.googleapis.com \
  --project="${RUN_PROJECT}"

if [[ "${SKIP_BUILD}" == "false" ]]; then
  echo "==> Building and pushing image via Cloud Build (${CICD_PROJECT})"
  run_cmd gcloud builds submit "${REPO_ROOT}" \
    "${ACCOUNT_ARGS[@]}" \
    --project="${CICD_PROJECT}" \
    --region="${REGION}" \
    --default-buckets-behavior=regional-user-owned-bucket \
    --config="${SCRIPT_DIR}/cloudbuild.yaml" \
    --substitutions="_TAG=${TAG},_REGION=${REGION},_GAR_REPO=${GAR_REPO},_IMAGE_NAME=${SERVICE_NAME}"
fi

SECRETS_ARG=""
check_secret() {
  local secret_name="$1"
  if [[ "$DRY_RUN" == "true" ]]; then
    return 0
  fi
  gcloud secrets describe "${secret_name}" "${ACCOUNT_ARGS[@]}" --project="${RUN_PROJECT}" >/dev/null 2>&1
}

bind_secret_accessor() {
  local secret_name="$1"
  if [[ -z "${SERVICE_ACCOUNT}" ]]; then
    return 0
  fi
  run_cmd gcloud secrets add-iam-policy-binding "${secret_name}" \
    "${ACCOUNT_ARGS[@]}" \
    --project="${RUN_PROJECT}" \
    --member="serviceAccount:${SERVICE_ACCOUNT}" \
    --role="roles/secretmanager.secretAccessor" \
    --quiet
}

if check_secret "shelfbox-session-secret"; then
  bind_secret_accessor "shelfbox-session-secret"
  SECRETS_ARG="${SECRETS_ARG:+${SECRETS_ARG},}SESSION_SECRET=shelfbox-session-secret:latest"
else
  echo "WARN: Secret 'shelfbox-session-secret' not found in ${RUN_PROJECT}."
fi

if check_secret "shelfbox-key-encryption-secret"; then
  bind_secret_accessor "shelfbox-key-encryption-secret"
  SECRETS_ARG="${SECRETS_ARG:+${SECRETS_ARG},}KEY_ENCRYPTION_SECRET=shelfbox-key-encryption-secret:latest"
else
  echo "WARN: Secret 'shelfbox-key-encryption-secret' not found in ${RUN_PROJECT} (required in firebase/firestore mode)."
fi

SHOULD_MOUNT_GEMINI_KEY="false"
if [[ "${MOUNT_GEMINI_API_KEY_SECRET}" == "true" ]]; then
  SHOULD_MOUNT_GEMINI_KEY="true"
elif [[ "${MOUNT_GEMINI_API_KEY_SECRET}" == "auto" && "${GEMINI_SERVER_BACKEND}" != "vertex" && "${GEMINI_SERVER_BACKEND}" != "vertexai" ]]; then
  SHOULD_MOUNT_GEMINI_KEY="true"
fi

if [[ "${SHOULD_MOUNT_GEMINI_KEY}" == "true" ]]; then
  if check_secret "shelfbox-gemini-api-key"; then
    bind_secret_accessor "shelfbox-gemini-api-key"
    SECRETS_ARG="${SECRETS_ARG:+${SECRETS_ARG},}GEMINI_API_KEY=shelfbox-gemini-api-key:latest"
  else
    echo "INFO: Optional secret 'shelfbox-gemini-api-key' not found in ${RUN_PROJECT} (using ${GEMINI_SERVER_BACKEND} backend / user BYOK)."
  fi
else
  echo "INFO: Skipping 'shelfbox-gemini-api-key' secret mount (Vertex AI ADC mode; AI Studio secret isolated)."
fi

ENV_VARS="STORAGE_BACKEND=firestore|FIRESTORE_PROJECT_ID=${RUN_PROJECT}|FIRESTORE_DATABASE_ID=${FIRESTORE_DATABASE_ID}|GCS_BUCKET=${GCS_BUCKET}|AUTH_MODE=${AUTH_MODE}|FIREBASE_PROJECT_ID=${FIREBASE_PROJECT_ID}|FIREBASE_AUTH_DOMAIN=${FIREBASE_AUTH_DOMAIN}|GEMINI_SERVER_BACKEND=${GEMINI_SERVER_BACKEND}|VERTEX_PROJECT_ID=${VERTEX_PROJECT_ID}|VERTEX_LOCATION=${VERTEX_LOCATION}|GEMINI_VISION_MODEL=${GEMINI_VISION_MODEL}|GEMINI_SUMMARY_MODEL=${GEMINI_SUMMARY_MODEL}|GEMINI_LIVE_MODEL=${GEMINI_LIVE_MODEL}|GEMINI_LIVE_VOICE=${GEMINI_LIVE_VOICE}|ENABLE_GEMINI_SEARCH_GROUNDING=${ENABLE_GEMINI_SEARCH_GROUNDING}|GEMINI_SUMMARY_THINKING_LEVEL=${GEMINI_SUMMARY_THINKING_LEVEL}|GEMINI_SUMMARY_MAX_OUTPUT_TOKENS=${GEMINI_SUMMARY_MAX_OUTPUT_TOKENS}|ALLOW_SERVER_GEMINI_KEY=${ALLOW_SERVER_GEMINI_KEY}|STARTER_SCAN_LIMIT=${STARTER_SCAN_LIMIT}|STARTER_VOICE_LIMIT=${STARTER_VOICE_LIMIT}|STARTER_QUICK_SCAN_LIMIT=${STARTER_QUICK_SCAN_LIMIT}|SERVER_DAILY_SCAN_CAP=${SERVER_DAILY_SCAN_CAP}|SERVER_DAILY_VOICE_CAP=${SERVER_DAILY_VOICE_CAP}|SERVER_DAILY_QUICK_SCAN_CAP=${SERVER_DAILY_QUICK_SCAN_CAP}|SERVER_DAILY_ENRICH_CAP=${SERVER_DAILY_ENRICH_CAP}|SERVER_DAILY_GROUNDING_CAP=${SERVER_DAILY_GROUNDING_CAP}|ENRICH_MISSING_BATCH_LIMIT=${ENRICH_MISSING_BATCH_LIMIT}|SCAN_DEFAULT_MODE=${SCAN_DEFAULT_MODE}|SCAN_MAX_DIM_SINGLE_SHELF=${SCAN_MAX_DIM_SINGLE_SHELF}|SCAN_MAX_DIM_FULL_SHELF=${SCAN_MAX_DIM_FULL_SHELF}|SCAN_MAX_DIM_QUICK_IDENTIFY=${SCAN_MAX_DIM_QUICK_IDENTIFY}|SCAN_MAX_DIM_COVER=${SCAN_MAX_DIM_COVER}|SCAN_POLL_INTERVAL_MS=${SCAN_POLL_INTERVAL_MS}|SCAN_STREAM_KEEPALIVE_SEC=${SCAN_STREAM_KEEPALIVE_SEC}|VISION_SINGLE_SHELF_RESOLUTION=${VISION_SINGLE_SHELF_RESOLUTION}|VISION_FULL_SHELF_RESOLUTION=${VISION_FULL_SHELF_RESOLUTION}|VISION_TILE_TIMEOUT_SEC=${VISION_TILE_TIMEOUT_SEC}|VISION_TILE_MAX_RETRIES=${VISION_TILE_MAX_RETRIES}|VISION_TILE_RETRY_BASE_MS=${VISION_TILE_RETRY_BASE_MS}|VISION_TILE_WORKERS=${VISION_TILE_WORKERS}|VISION_BOOKS_PER_TILE=${VISION_BOOKS_PER_TILE}|VISION_MAX_TILES=${VISION_MAX_TILES}|VISION_TRIAGE_TIMEOUT_SEC=${VISION_TRIAGE_TIMEOUT_SEC}|VISION_SINGLE_TRIAGE_TIMEOUT_SEC=${VISION_SINGLE_TRIAGE_TIMEOUT_SEC}|HTTP_WRITE_TIMEOUT_SEC=${HTTP_WRITE_TIMEOUT_SEC}"

if [[ -n "${FIREBASE_API_KEY}" ]]; then
  ENV_VARS="${ENV_VARS}|FIREBASE_API_KEY=${FIREBASE_API_KEY}"
fi
if [[ -n "${FIREBASE_APP_ID}" ]]; then
  ENV_VARS="${ENV_VARS}|FIREBASE_APP_ID=${FIREBASE_APP_ID}"
fi
if [[ -n "${PUBLIC_BASE_URL}" ]]; then
  ENV_VARS="${ENV_VARS}|PUBLIC_BASE_URL=${PUBLIC_BASE_URL}"
fi
if [[ -n "${ALLOWED_ORIGINS}" ]]; then
  ENV_VARS="${ENV_VARS}|ALLOWED_ORIGINS=${ALLOWED_ORIGINS}"
fi
if [[ -n "${UNLIMITED_EMAILS}" ]]; then
  ENV_VARS="${ENV_VARS}|UNLIMITED_EMAILS=${UNLIMITED_EMAILS}"
fi
if [[ -n "${USER_QUOTA_OVERRIDES}" ]]; then
  ENV_VARS="${ENV_VARS}|USER_QUOTA_OVERRIDES=${USER_QUOTA_OVERRIDES}"
fi

echo "==> Applying 30-day scan photo GCS lifecycle policy to gs://${GCS_BUCKET}"
run_cmd gcloud storage buckets update "gs://${GCS_BUCKET}" \
  "${ACCOUNT_ARGS[@]}" \
  --project="${RUN_PROJECT}" \
  --lifecycle-file="${SCRIPT_DIR}/gcs-lifecycle.json" || true

DEPLOY_ARGS=(
  gcloud run deploy "${SERVICE_NAME}"
  "${ACCOUNT_ARGS[@]}"
  --project="${RUN_PROJECT}"
  --region="${REGION}"
  --image="${IMAGE_URI}"
  --execution-environment=gen2
  --allow-unauthenticated
  --min-instances=0
  --max-instances=2
  --concurrency=80
  --timeout=3600
  --cpu=1
  --memory=512Mi
  --cpu-boost
  --session-affinity
  --set-env-vars="^|^${ENV_VARS}"
)

if [[ -n "${SERVICE_ACCOUNT}" ]]; then
  DEPLOY_ARGS+=(--service-account="${SERVICE_ACCOUNT}")
fi
if [[ -n "${SECRETS_ARG}" ]]; then
  DEPLOY_ARGS+=(--set-secrets="${SECRETS_ARG}")
fi

echo "==> Deploying ${SERVICE_NAME} to Cloud Run (${RUN_PROJECT}/${REGION})"
run_cmd "${DEPLOY_ARGS[@]}"

if [[ "$DRY_RUN" == "false" ]]; then
  SERVICE_URL="$(gcloud run services describe "${SERVICE_NAME}" "${ACCOUNT_ARGS[@]}" --project="${RUN_PROJECT}" --region="${REGION}" --format='value(status.url)')"
  echo "==> Deployed URL: ${SERVICE_URL}"
  echo "==> Verify endpoints:"
  echo "    curl -sf \"${SERVICE_URL}/livez\""
  echo "    curl -sf \"${SERVICE_URL}/readyz\""
  echo "    curl -sf \"${SERVICE_URL}/api/auth/config\""
fi
