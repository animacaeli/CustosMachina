<script lang="ts" setup>
import { onMounted, reactive, ref } from 'vue';
import { useRouter } from 'vue-router';

import { preferences } from '@vben/preferences';
import { useAccessStore } from '@vben/stores';

import { message } from 'ant-design-vue';

import { getAccessCodesApi, loginApi } from '#/api/core';
import { requestClient } from '#/api/request';
import { useAuthStore } from '#/store';

import ImQrLogin from './components/im-qr-login.vue';

defineOptions({ name: 'Login' });

const router = useRouter();
const authStore = useAuthStore();
const accessStore = useAccessStore();

// 扫码成功：保存双 token 并进入首页
async function onQrSuccess(payload: {
  accessToken: string;
  refreshToken: string;
}) {
  accessStore.setAccessToken(payload.accessToken);
  accessStore.setRefreshToken(payload.refreshToken);
  await afterLogin();
}

// 登录后公共收尾：拉用户信息与权限码（与 qrcode-login 路径保持一致）
async function afterLogin() {
  const [, accessCodes] = await Promise.all([
    authStore.fetchUserInfo(),
    getAccessCodesApi(),
  ]);
  accessStore.setAccessCodes(accessCodes);
  await router.push({ path: preferences.app.defaultHomePath, replace: true });
}

// --- 超管登录（账密） ---
const showAdmin = ref(false);
const setupChecked = ref(false);
const triedQr = ref(false);

// IM 未配置/不可达时自动降级到账密表单（全新部署首屏不该是一个报错）
function onQrUnavailable() {
  if (triedQr.value) message.warning('扫码登录暂不可用，请使用账号密码登录');
  showAdmin.value = true;
}
const adminLoading = ref(false);
const form = reactive({ password: '', username: '' });

async function adminLogin() {
  if (!form.username || !form.password) {
    message.warning('请输入账号与密码');
    return;
  }
  adminLoading.value = true;
  try {
    const result = await loginApi({
      password: form.password,
      username: form.username,
    });
    if (result.accessToken) {
      accessStore.setAccessToken(result.accessToken);
      if (result.refreshToken) {
        accessStore.setRefreshToken(result.refreshToken);
      }
      await afterLogin();
    }
  } catch {
    // 错误信息由全局拦截器弹出
  } finally {
    adminLoading.value = false;
  }
}

onMounted(async () => {
  // 首启检测：未初始化跳 setup 向导
  try {
    const resp = await requestClient.get<{ needed: boolean }>('/setup/status');
    if (resp.needed) {
      await router.replace({ path: '/auth/setup' });
      return;
    }
  } catch {
    // 检测失败不阻塞登录
  }
  setupChecked.value = true;
});
</script>

<template>
  <div class="flex w-full max-w-[380px] flex-col items-center">
    <!-- 扫码视图（说明文案在 ImQrLogin 内按提供商显示） -->
    <a-spin v-if="!setupChecked" />
    <template v-else-if="!showAdmin">
      <h2 class="mb-6 text-2xl font-semibold">欢迎回来 👋🏻</h2>
      <ImQrLogin @success="onQrSuccess" @unavailable="onQrUnavailable" />
      <a-button class="mt-4" @click="showAdmin = true">超管登录</a-button>
    </template>

    <!-- 超管账密视图 -->
    <template v-else>
      <h2 class="mb-1 text-2xl font-semibold">管理员登录</h2>
      <p class="text-muted-foreground mb-6 text-sm">仅平台管理员使用</p>
      <a-form class="w-full" layout="vertical" @submit.prevent>
        <a-form-item label="登录账号" required>
          <a-input
            v-model:value="form.username"
            placeholder="本地超管账号"
            @press-enter="adminLogin"
          />
        </a-form-item>
        <a-form-item label="密码" required>
          <a-input-password
            v-model:value="form.password"
            @press-enter="adminLogin"
          />
        </a-form-item>
        <a-button
          block
          :loading="adminLoading"
          type="primary"
          @click="adminLogin"
        >
          登 录
        </a-button>
      </a-form>
      <a-button
        size="small"
        type="link"
        class="mt-3"
        @click="
          () => {
            triedQr = true;
            showAdmin = false;
          }
        "
      >
        ← 返回扫码登录
      </a-button>
    </template>
  </div>
</template>
