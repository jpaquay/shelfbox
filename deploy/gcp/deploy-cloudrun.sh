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
FIRESTORE_DATABASE_ID="${FIRESTORE_DATABASE_ID:-(default)}"
GCS_BUCKET="${GCS_BUCKET:-}"
AUTH_MODE="${AUTH_MODE:-firebase}"
FIREBASE_PROJECT_ID="${FIREBASE_PROJECT_ID:-${RUN_PROJECT}}"
FIREBASE_API_KEY="${FIREBASE_API_KEY:-}"
FIREBASE_AUTH_DOMAIN="${FIREBASE_AUTH_DOMAIN:-}"
FIREBASE_APP_ID="${FIREBASE_APP_ID:-}"
PUBLIC_BASE_URL="${PUBLIC_BASE_URL:-}"
ALLOWED_ORIGINS="${ALLOWED_ORIGINS:-}"
GEMINI_VISION_MODEL="${GEMINI_VISION_MODEL:-gemini-4-helium}"
GEMINI_SUMMARY_MODEL="${GEMINI_SUMMARY_MODEL:-gemini-3.5-flash-lite}"
GEMINI_LIVE_MODEL="${GEMINI_LIVE_MODEL:-gemini-live-1}"
GEMINI_LIVE_VOICE="${GEMINI_LIVE_VOICE:-Puck}"
ALLOW_SERVER_GEMINI_KEY="${ALLOW_SERVER_GEMINI_KEY:-true}"
STARTER_SCAN_LIMIT="${STARTER_SCAN_LIMIT:-5}"
STARTER_VOICE_LIMIT="${STARTER_VOICE_LIMIT:-5}"
SERVER_DAILY_SCAN_CAP="${SERVER_DAILY_SCAN_CAP:-25}"
SERVER_DAILY_VOICE_CAP="${SERVER_DAILY_VOICE_CAP:-25}"
UNLIMITED_EMAILS="${UNLIMITED_EMAILS:-}"

TAG="${TAG:-$(git -C "${REPO_ROOT}" rev-parse --short HEAD 2>/dev/null || date +%Y%m%d%H%M)}"

DRY_RUN=false
SKIP_BUILD=false
for arg in "$@"; do
  case "$arg" in
    --dry-run) DRY_RUN=true ;;
    --skip-build) SKIP_BUILD=true ;;
    -h|--help)
      cat <<EOF
Usage: RUN_PROJECT=<gcp-project-id> $0 [--dry-run] [--skip-build]

Environment variables:
  RUN_PROJECT              Target GCP project ID for Cloud Run & Firestore (required)
  CICD_PROJECT             GCP project hosting Cloud Build & Artifact Registry (default: RUN_PROJECT)
  REGION                   GCP region (default: europe-west1)
  SERVICE_NAME             Cloud Run service name (default: shelfbox)
  GAR_REPO                 Artifact Registry Docker repository (default: shelfbox)
  SERVICE_ACCOUNT          Runtime service account email
  FIRESTORE_DATABASE_ID    Firestore database ID (default: (default))
  GCS_BUCKET               Cloud Storage bucket for covers & scan photos (default: <RUN_PROJECT>-shelfbox-media)
  AUTH_MODE                firebase or none (default: firebase)
  FIREBASE_PROJECT_ID      Firebase project ID (default: RUN_PROJECT)
  FIREBASE_API_KEY         Firebase Web App API key
  FIREBASE_AUTH_DOMAIN     Firebase Auth domain (default: <FIREBASE_PROJECT_ID>.firebaseapp.com)
  FIREBASE_APP_ID          Firebase Web App ID
  PUBLIC_BASE_URL          Public HTTPS base URL (e.g. https://books.example.com)
  ALLOWED_ORIGINS          Comma-separated WebSocket allowed origins
  UNLIMITED_EMAILS         Comma-separated verified Google emails with unlimited server-key quota
  TAG                      Image tag (default: git short SHA)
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
IMAGE_URI="${REGION}-docker.pkg.dev/${CICD_PROJECT}/${GAR_REPO}/${SERVICE_NAME}:${TAG}"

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
  ACTIVE_ACCOUNT="$(gcloud auth list --filter=status:ACTIVE --format='value(account)' | head -n1 || true)"
  if [[ -z "${ACTIVE_ACCOUNT}" ]]; then
    echo "ERROR: No active gcloud account. Run 'gcloud auth login' first." >&2
    exit 1
  fi
  echo "==> Authenticated as: ${ACTIVE_ACCOUNT}"
fi

echo "==> Ensuring required APIs on ${RUN_PROJECT}"
run_cmd gcloud services enable \
  run.googleapis.com \
  firestore.googleapis.com \
  storage.googleapis.com \
  secretmanager.googleapis.com \
  firebase.googleapis.com \
  identitytoolkit.googleapis.com \
  --project="${RUN_PROJECT}"

if [[ "${SKIP_BUILD}" == "false" ]]; then
  echo "==> Building and pushing image via Cloud Build (${CICD_PROJECT})"
  run_cmd gcloud builds submit "${REPO_ROOT}" \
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
  gcloud secrets describe "${secret_name}" --project="${RUN_PROJECT}" >/dev/null 2>&1
}

bind_secret_accessor() {
  local secret_name="$1"
  if [[ -z "${SERVICE_ACCOUNT}" ]]; then
    return 0
  fi
  run_cmd gcloud secrets add-iam-policy-binding "${secret_name}" \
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

if check_secret "shelfbox-gemini-api-key"; then
  bind_secret_accessor "shelfbox-gemini-api-key"
  SECRETS_ARG="${SECRETS_ARG:+${SECRETS_ARG},}GEMINI_API_KEY=shelfbox-gemini-api-key:latest"
else
  echo "WARN: Secret 'shelfbox-gemini-api-key' not found in ${RUN_PROJECT} (users must add their own key in Settings)."
fi

ENV_VARS="STORAGE_BACKEND=firestore|FIRESTORE_PROJECT_ID=${RUN_PROJECT}|FIRESTORE_DATABASE_ID=${FIRESTORE_DATABASE_ID}|GCS_BUCKET=${GCS_BUCKET}|AUTH_MODE=${AUTH_MODE}|FIREBASE_PROJECT_ID=${FIREBASE_PROJECT_ID}|FIREBASE_AUTH_DOMAIN=${FIREBASE_AUTH_DOMAIN}|GEMINI_VISION_MODEL=${GEMINI_VISION_MODEL}|GEMINI_SUMMARY_MODEL=${GEMINI_SUMMARY_MODEL}|GEMINI_LIVE_MODEL=${GEMINI_LIVE_MODEL}|GEMINI_LIVE_VOICE=${GEMINI_LIVE_VOICE}|ALLOW_SERVER_GEMINI_KEY=${ALLOW_SERVER_GEMINI_KEY}|STARTER_SCAN_LIMIT=${STARTER_SCAN_LIMIT}|STARTER_VOICE_LIMIT=${STARTER_VOICE_LIMIT}|SERVER_DAILY_SCAN_CAP=${SERVER_DAILY_SCAN_CAP}|SERVER_DAILY_VOICE_CAP=${SERVER_DAILY_VOICE_CAP}"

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

echo "==> Applying 30-day scan photo GCS lifecycle policy to gs://${GCS_BUCKET}"
run_cmd gcloud storage buckets update "gs://${GCS_BUCKET}" \
  --project="${RUN_PROJECT}" \
  --lifecycle-file="${SCRIPT_DIR}/gcs-lifecycle.json" || true

DEPLOY_ARGS=(
  gcloud run deploy "${SERVICE_NAME}"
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
  SERVICE_URL="$(gcloud run services describe "${SERVICE_NAME}" --project="${RUN_PROJECT}" --region="${REGION}" --format='value(status.url)')"
  echo "==> Deployed URL: ${SERVICE_URL}"
  echo "==> Verify endpoints:"
  echo "    curl -sf \"${SERVICE_URL}/healthz\""
  echo "    curl -sf \"${SERVICE_URL}/readyz\""
  echo "    curl -sf \"${SERVICE_URL}/api/auth/config\""
fi
