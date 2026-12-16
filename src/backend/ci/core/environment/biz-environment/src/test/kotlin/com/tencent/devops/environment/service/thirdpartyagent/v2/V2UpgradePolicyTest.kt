/*
 * Tencent is pleased to support the open source community by making BK-CI 蓝鲸持续集成平台 available.
 *
 * Copyright (C) 2019 Tencent.  All rights reserved.
 *
 * BK-CI 蓝鲸持续集成平台 is licensed under the MIT license.
 *
 * A copy of the MIT License is included in this file.
 *
 *
 * Terms of the MIT License:
 * ---------------------------------------------------
 * Permission is hereby granted, free of charge, to any person obtaining a copy of this software and associated
 * documentation files (the "Software"), to deal in the Software without restriction, including without limitation the
 * rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies of the Software, and to
 * permit persons to whom the Software is furnished to do so, subject to the following conditions:
 *
 * The above copyright notice and this permission notice shall be included in all copies or substantial portions of
 * the Software.
 *
 * THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT
 * LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN
 * NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY,
 * WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
 * SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
 */

package com.tencent.devops.environment.service.thirdpartyagent.v2

import com.github.benmanes.caffeine.cache.Cache
import com.tencent.devops.common.api.pojo.agent.DockerInitFileInfo
import com.tencent.devops.common.api.pojo.agent.UpgradeItem
import com.tencent.devops.common.api.util.HashUtil
import com.tencent.devops.environment.dao.thirdpartyagent.v2.AgentV2Dao
import com.tencent.devops.environment.model.AgentProps
import com.tencent.devops.environment.pojo.AgentUpgradeType
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.AgentPropsScope
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.AgentScope
import com.tencent.devops.environment.service.thirdpartyagent.upgrade.ProjectScope
import com.tencent.devops.model.environment.tables.records.TEnvironmentThirdpartyAgentRecord
import io.mockk.every
import io.mockk.mockk
import io.mockk.verify
import java.util.concurrent.TimeUnit
import org.junit.jupiter.api.Assertions.assertEquals
import org.junit.jupiter.api.Assertions.assertFalse
import org.junit.jupiter.api.Assertions.assertTrue
import org.junit.jupiter.api.BeforeEach
import org.junit.jupiter.api.Test
import org.springframework.test.util.ReflectionTestUtils

class V2UpgradePolicyTest {
    private val props = mockk<AgentPropsScope>(relaxed = true)
    private val scope = mockk<AgentScope>(relaxed = true)
    private val projects = mockk<ProjectScope>(relaxed = true)
    private val dao = mockk<AgentV2Dao>()
    private val policy = V2UpgradePolicy(mockk(), dao, props, scope, projects)
    private val agent = TEnvironmentThirdpartyAgentRecord().apply {
        id = 13L
        projectId = "p"
        os = "LINUX"
        version = "worker-1"
        masterVersion = "go-1"
    }
    private val id = HashUtil.encodeLongId(agent.id)
    private val current = AgentProps(
        "amd64", listOf("jdk", "17", "old"), null, DockerInitFileInfo("", true), null, null
    )

    @BeforeEach
    fun setUp() {
        every { props.getAgentVersion() } returns "go-2"
        every { props.getWorkerVersion() } returns "worker-2"
        every { props.getJdkVersion("LINUX", "amd64") } returns "new"
        every { props.getDockerInitFileMd5("LINUX") } returns "latest"
        every { props.parseAgentProps(any()) } returns current
        every { scope.checkCanUpgrade(id) } returns true
        every { scope.getAgentMaxUpgradeCount() } returns null
        every { projects.checkInPriorityUpgradeProjectOrEmpty("p", any()) } returns true
    }

    private fun decide() = policy.components(agent, id, current)

    @Test
    fun `V2 首次缺少初始化文件时无需 V1 轮询即可入选`() {
        agent.version = "worker-2"
        agent.masterVersion = "go-2"
        every { props.getJdkVersion(any(), any()) } returns "old"
        assertTrue(policy.isCandidate(agent, "go-2", "worker-2", false))
        assertEquals(UpgradeItem(false, false, false, true), decide())
        every { scope.checkLockUpgrade(id, AgentUpgradeType.DOCKER_INIT_FILE) } returns true
        assertFalse(policy.isCandidate(agent, "go-2", "worker-2", false))
        assertEquals(UpgradeItem(false, false, false, false), decide())
    }

    @Test
    fun `V2 发送时复查名单和组件锁，强升不能突破锁定和稳定版保护`() {
        assertEquals(UpgradeItem(true, true, true, true), decide())
        every { scope.checkCanUpgrade(id) } returns false
        assertEquals(UpgradeItem(false, false, false, false), decide())
        every { scope.checkForceUpgrade(id, any()) } returns true
        every { scope.checkLockUpgrade(id, AgentUpgradeType.JDK) } returns true
        every { props.checkInReleaseVersion("go-1") } returns true
        assertEquals(UpgradeItem(false, true, false, true), decide())
    }

    @Test
    fun `本轮预算统计供组件复核复用，下一轮和缓存到期后读取最新数量`() {
        every { scope.getAgentMaxUpgradeCount() } returns 5L
        every { dao.countByMasterVersion(any(), "go-2") } returnsMany listOf(4L, 5L, 3L)
        assertEquals(4L, policy.refreshVersionCount("go-2"))
        repeat(3) { assertTrue(decide().agent) }
        verify(exactly = 1) { dao.countByMasterVersion(any(), "go-2") }

        // 新一轮计算预算不能沿用上一轮的余额。
        assertEquals(5L, policy.refreshVersionCount("go-2"))
        assertFalse(decide().agent)
        verify(exactly = 2) { dao.countByMasterVersion(any(), "go-2") }

        val cache = ReflectionTestUtils.getField(policy, "versionCounts") as Cache<*, *>
        val expiration = cache.policy().expireAfterWrite().get()
        assertEquals(5L, expiration.getExpiresAfter(TimeUnit.SECONDS))
        expiration.setExpiresAfter(0, TimeUnit.SECONDS)
        assertTrue(decide().agent)
        verify(exactly = 3) { dao.countByMasterVersion(any(), "go-2") }
    }

    @Test
    fun `V2 灰度上限不影响 Worker 独立的项目规则`() {
        every { scope.getAgentMaxUpgradeCount() } returns 5L
        every { dao.countByMasterVersion(any(), "go-2") } returns 5L
        assertEquals(UpgradeItem(false, true, false, false), decide())
        every { projects.checkDenyUpgradeProject("p", AgentUpgradeType.WORKER) } returns true
        assertFalse(policy.isCandidate(agent, "go-2", "worker-2", true))
        assertEquals(UpgradeItem(false, false, false, false), decide())
    }
}
